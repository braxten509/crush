package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/accounts"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
	"github.com/charmbracelet/crush/internal/message"
)

// The fallback order (options.fallback, package fallback): before each turn
// and whenever a turn runs out of usage, the coordinator asks the order
// where the chat goes and carries it out: it switches the large model to
// another account or model, waits for an account to refill, or spends a
// Codex account's free refill. Each move adds a line to the chat. Before a
// chat moves to an account, the account is checked quietly (fallbackReady)
// and skipped when it has no room (owner, 2026-10-21).

// fallbackGuessOut is how long an account that ran out without saying
// until when counts as out.
const fallbackGuessOut = 30 * time.Minute

// fallbackCapacityOut is how long a single model counts as busy after a
// server capacity rejection ("Selected model is at capacity").
const fallbackCapacityOut = 6 * time.Minute

// fallbackOut is an account that ran out: until when, and whether that
// time came from the provider or is a guess.
type fallbackOut struct {
	until time.Time
	known bool
	// room is the percent the usage reading still showed when it ran out.
	// A later reading with more room means the account refilled (a
	// refill bought on claude.ai, a window that reset early), and the
	// mark is dropped (owner, 2026-11-17: the sidebar showed the refill
	// but the chat kept falling back).
	room float64
	// windowReset is the earliest future window reset seen when the mark was
	// recorded; a later reading whose reset moved forward proves the window
	// rolled over even when the pre-error cached room was stale at 100%.
	windowReset time.Time
	// sticky keeps non-quota marks (capacity cooldowns and sign-in errors)
	// from being cleared early by quota readings.
	sticky bool
}

// readingSnapshot is the lowest percent left and earliest future reset time
// the usage store shows on an account for a model at now (model "" reads the
// account's shared limits only), and whether any limits exist.
func readingSnapshot(a fallback.Account, model string, now time.Time) (room float64, earliestReset time.Time, ok bool) {
	limits := cliagent.AccountLimits(a.Kind, a.ID, model)
	if len(limits) == 0 {
		return 0, time.Time{}, false
	}
	room = 100.0
	for _, l := range limits {
		room = min(room, limitLeftAt(l, now))
		if !l.ResetsAt.IsZero() && l.ResetsAt.After(now) && (earliestReset.IsZero() || l.ResetsAt.Before(earliestReset)) {
			earliestReset = l.ResetsAt
		}
	}
	return room, earliestReset, true
}

// dropRefilled forgets every quota out mark whose account or model now shows
// more room (or rolled over to a newer reset window) than when it ran out,
// and tracks lower room when a lagged reading catches up to 0%.
func (c *coordinator) dropRefilled(now time.Time) {
	c.fallback.mu.Lock()
	marks := make(map[outKey]fallbackOut, len(c.fallback.out))
	for k, o := range c.fallback.out {
		marks[k] = o
	}
	c.fallback.mu.Unlock()
	var gone []outKey
	lowered := map[outKey]fallbackOut{}
	for k, o := range marks {
		if o.sticky {
			continue
		}
		if k.acct.Kind == config.TypeAGYCLI && k.model == "" {
			gone = append(gone, k)
			continue
		}
		room, reset, ok := readingSnapshot(k.acct, k.model, now)
		if !ok {
			continue
		}
		rolledOver := !o.windowReset.IsZero() && reset.After(o.windowReset) && room > 0
		if room > o.room || rolledOver {
			gone = append(gone, k)
			continue
		}
		if room < o.room || (o.windowReset.IsZero() && !reset.IsZero()) {
			updated := o
			if room < updated.room {
				updated.room = room
			}
			if updated.windowReset.IsZero() && !reset.IsZero() {
				updated.windowReset = reset
			}
			lowered[k] = updated
		}
	}
	if len(gone) == 0 && len(lowered) == 0 {
		return
	}
	c.fallback.mu.Lock()
	for _, k := range gone {
		if o, ok := c.fallback.out[k]; ok && o == marks[k] {
			delete(c.fallback.out, k)
		}
	}
	for k, updated := range lowered {
		if o, ok := c.fallback.out[k]; ok && o == marks[k] {
			c.fallback.out[k] = updated
		}
	}
	c.fallback.mu.Unlock()
	if len(gone) > 0 {
		slog.Info("The fallback order counts refilled accounts as usable again", "count", len(gone))
	}
	c.saveFallbackMemory()
}

// outKey is what ran out: a whole account (model ""), or one model on it
// when the limit named that model alone ("You've hit your Fable limit"),
// so the account's other models stay usable.
type outKey struct {
	acct  fallback.Account
	model string
}

// fallbackState is the coordinator's memory of the order between turns.
type fallbackState struct {
	mu  sync.Mutex
	out map[outKey]fallbackOut
	// active counts in-flight fallback handoff checks per session so the
	// chat and workspace stay busy while accounts are verified and switched.
	active map[string]int
	// ret is each chat's planned way back, by chat: every chat follows the
	// order on its own model (owner, 2026-10-24).
	ret map[string]*fallback.Return
	// now is the clock and send continues a chat; tests replace them.
	now  func() time.Time
	send func(sessionID string)
}

func (c *coordinator) beginFallbackCheck(sessionID string) func() {
	c.fallback.mu.Lock()
	if c.fallback.active == nil {
		c.fallback.active = map[string]int{}
	}
	c.fallback.active[sessionID]++
	c.fallback.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.fallback.mu.Lock()
			if n := c.fallback.active[sessionID]; n <= 1 {
				delete(c.fallback.active, sessionID)
			} else {
				c.fallback.active[sessionID] = n - 1
			}
			c.fallback.mu.Unlock()
		})
	}
}

func (c *coordinator) fallbackCheckActive(sessionID string) bool {
	c.fallback.mu.Lock()
	defer c.fallback.mu.Unlock()
	return c.fallback.active[sessionID] > 0
}

func (c *coordinator) anyFallbackCheckActive() bool {
	c.fallback.mu.Lock()
	defer c.fallback.mu.Unlock()
	return len(c.fallback.active) > 0
}

func (c *coordinator) fallbackBusySessions() []string {
	c.fallback.mu.Lock()
	defer c.fallback.mu.Unlock()
	if len(c.fallback.active) == 0 {
		return nil
	}
	ids := make([]string, 0, len(c.fallback.active))
	for id, n := range c.fallback.active {
		if n > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *fallbackState) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// chatSelection is the model the chat runs on, as saved with it.
func (c *coordinator) chatSelection(ctx context.Context, sessionID string) (config.SelectedModel, bool) {
	chat, err := c.sessions.Get(ctx, sessionID)
	if err != nil || len(chat.Model) == 0 {
		return config.SelectedModel{}, false
	}
	var m config.SelectedModel
	if err := json.Unmarshal(chat.Model, &m); err != nil || m.Provider == "" || m.Model == "" {
		return config.SelectedModel{}, false
	}
	return m, true
}

// chatReturn is the chat's planned way back, if any.
func (c *coordinator) chatReturn(sessionID string) *fallback.Return {
	c.fallback.mu.Lock()
	defer c.fallback.mu.Unlock()
	return c.fallback.ret[sessionID]
}

func (c *coordinator) providerKind(provider string) catwalk.Type {
	return fallbackKind(c.cfg.Config(), provider)
}

func fallbackKind(cfg *config.Config, provider string) catwalk.Type {
	p, ok := cfg.Providers.Get(provider)
	if !ok {
		return ""
	}
	if config.IsCLIProviderType(p.Type) {
		return p.Type
	}
	// API providers can share a protocol while using separate credentials.
	return catwalk.Type(provider)
}

func (c *coordinator) fallbackUseCredits() bool {
	if cfg := c.cfg.Config(); cfg != nil && cfg.Options != nil {
		if cfg.Options.FallbackUseCredits != nil {
			return *cfg.Options.FallbackUseCredits
		}
		if cfg.Options.Fallback != nil && cfg.Options.Fallback.UseCredits != nil {
			return *cfg.Options.Fallback.UseCredits
		}
	}
	return true
}

// fallbackReadings reads accounts from the usage store, for a model: the
// limits the account shares and the model's own. The accounts and models
// that ran out, and the accounts this decision skipped, count as full.
func (c *coordinator) fallbackReadings(now time.Time, skip map[fallback.Account]bool) fallback.Readings {
	c.dropRefilled(now)
	c.fallback.mu.Lock()
	out := make(map[outKey]fallbackOut, len(c.fallback.out))
	for k, o := range c.fallback.out {
		if now.Before(o.until) {
			out[k] = o
		}
	}
	c.fallback.mu.Unlock()
	return func(a fallback.Account, model string, moveAt float64) fallback.Reading {
		limits := cliagent.AccountLimits(a.Kind, a.ID, model)
		r := fallback.Reading{Known: len(limits) > 0, Refills: cliagent.Refills(a.Kind, a.ID)}
		unknownReset := false
		for _, l := range limits {
			if !l.ResetsAt.IsZero() && !l.ResetsAt.After(now) {
				continue
			}
			used := l.Used
			r.Used = max(r.Used, used)
			if used < 100 && (moveAt <= 0 || used < moveAt) {
				continue
			}
			if l.ResetsAt.IsZero() {
				unknownReset = true
			}
			if l.ResetsAt.After(r.OpenAt) {
				r.OpenAt = l.ResetsAt
			}
		}
		if r.Used >= 100 && moveAt <= 0 && c.fallbackUseCredits() && cliagent.HasCredits(a.Kind, a.ID) {
			r.Used = 99
			r.OpenAt = time.Time{}
			unknownReset = false
		}
		if cfg := c.cfg.Config(); cfg != nil {
			if rule, ok := cfg.AccountStopRule(a.Kind, a.ID); ok {
				if blocked, _, openAt := evaluateAccountStopRule(rule, limits, now); blocked {
					r.Known, r.Used = true, 100
					if openAt.IsZero() {
						unknownReset = true
					} else if openAt.After(r.OpenAt) {
						r.OpenAt = openAt
					}
				}
			}
		}
		for k, o := range out {
			// A model's own mark counts for that model only.
			if k.acct != a || (k.model != "" && (model == "" || !cliagent.SameLimitModel(a.Kind, a.ID, k.model, model))) {
				continue
			}
			r.Known, r.Used = true, 100
			if o.known && o.until.After(r.OpenAt) {
				r.OpenAt = o.until
			}
		}
		if unknownReset {
			r.OpenAt = time.Time{}
		}
		if skip[a] {
			r.Known, r.Used = true, 100
		}
		return r
	}
}

// markOut counts acct as out until the reset time err names, else for
// fallbackGuessOut. model is the model the turn ran on: when err is that
// model's own limit, only the model counts as out there, and the account's
// other models keep their room. A capacity rejection marks only that model
// busy for a short cooldown and never looks refilled just because quota
// remains on the account.
func (c *coordinator) markOut(acct fallback.Account, model string, err error, now time.Time) {
	if errors.Is(err, ErrAccountBlocked) {
		return
	}
	if isCapacityError(err) {
		o := fallbackOut{until: now.Add(fallbackCapacityOut), known: true, room: 100, sticky: true}
		key := outKey{acct: acct, model: model}
		c.fallback.mu.Lock()
		if c.fallback.out == nil {
			c.fallback.out = map[outKey]fallbackOut{}
		}
		c.fallback.out[key] = o
		c.fallback.mu.Unlock()
		c.saveFallbackMemory()
		return
	}
	o := fallbackOut{until: now.Add(fallbackGuessOut)}
	if reset, ok := resetTime(err.Error(), now); ok && reset.After(now) {
		o = fallbackOut{until: reset, known: true}
	}
	key := outKey{acct: acct}
	// Scope to the model when the error names it, or when the tool tracks
	// limits per model group only (such as AGY, where Claude and Gemini have
	// separate quotas and readingSnapshot(acct, "") would return nothing).
	perModelOnly := acct.Kind == config.TypeAGYCLI ||
		(len(cliagent.AccountLimits(acct.Kind, acct.ID, "")) == 0 && len(cliagent.AccountLimits(acct.Kind, acct.ID, model)) > 0)
	if model != "" && (perModelOnly || cliagent.LimitNamesModel(acct.Kind, acct.ID, model, err.Error())) {
		key.model = model
	}
	if room, reset, ok := readingSnapshot(acct, key.model, now); ok {
		o.room = room
		o.windowReset = reset
	}
	c.fallback.mu.Lock()
	if c.fallback.out == nil {
		c.fallback.out = map[outKey]fallbackOut{}
	}
	c.fallback.out[key] = o
	c.fallback.mu.Unlock()
	c.saveFallbackMemory()
}

// markAuthOut marks an account unusable for fallbackGuessOut after a sign-in
// rejection so quota readings alone cannot bounce a chat back onto it.
func (c *coordinator) markAuthOut(acct fallback.Account, now time.Time) {
	c.fallback.mu.Lock()
	if c.fallback.out == nil {
		c.fallback.out = map[outKey]fallbackOut{}
	}
	c.fallback.out[outKey{acct: acct}] = fallbackOut{until: now.Add(fallbackGuessOut), room: 100, sticky: true}
	c.fallback.mu.Unlock()
	c.saveFallbackMemory()
}

// refilled forgets everything acct ran out of: a free refill resets all of
// its limits.
func (c *coordinator) refilled(acct fallback.Account) {
	c.fallback.mu.Lock()
	for k := range c.fallback.out {
		if k.acct == acct {
			delete(c.fallback.out, k)
		}
	}
	c.fallback.mu.Unlock()
	c.saveFallbackMemory()
}

// isCapacityError reports whether a turn failed because the chosen model or
// server is temporarily at capacity.
func isCapacityError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	return cliagent.MatchesCapacityText(err.Error())
}

// isUsageLimit reports whether a turn failed because its account ran out or
// its model hit a temporary capacity limit.
func isUsageLimit(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrAccountBlocked) {
		return true
	}
	if isCapacityError(err) {
		return true
	}
	if _, ok := resetTime(err.Error(), time.Now()); ok {
		return true
	}
	return cliagent.MatchesUsageLimitText(err.Error())
}

// fallbackHolds reports whether the fallback order steers a chat on this
// model, so the order, not the plain reset retry, decides what follows a
// usage limit.
func fallbackHolds(store *config.ConfigStore, m config.SelectedModel) bool {
	if store == nil {
		return false
	}
	cfg := store.Config()
	if cfg == nil || cfg.Options == nil || cfg.Options.Fallback == nil {
		return false
	}
	kindOf := func(provider string) catwalk.Type {
		return fallbackKind(cfg, provider)
	}
	if cfg.Options.Fallback.AccountsFirst && len(cfg.Accounts(kindOf(m.Provider))) > 0 {
		return true
	}
	provider, model := fallback.Chosen(m)
	if cfg.Options.Fallback.On && hasOwnFallbackList(*cfg.Options.Fallback, provider, model) {
		return true
	}
	order := fallback.Keep(fallback.For(*cfg.Options.Fallback, provider, model), kindOf, m, provider, model)
	return fallback.Position(order, kindOf, m) >= 0
}

// fallbackBeforeTurn moves the chat first when the order says so: back to
// an account that refilled, or on from one past its block's own limit.
func (c *coordinator) fallbackBeforeTurn(ctx context.Context, sessionID string) {
	if agent := c.currentAgent(); agent != nil && agent.IsSessionBusy(sessionID) {
		return
	}
	cur, ok := c.chatSelection(ctx, sessionID)
	if !ok {
		return
	}
	route := c.fallbackRoute(cur, cur, nil)
	if route.at < 0 {
		return
	}
	defer c.beginFallbackCheck(sessionID)()
	b := route.Blocks[route.at]
	acct := fallback.BlockAccount(b, c.providerKind)
	checks := c.checks(ctx)
	var curReading fallback.Reading
	if c.interactiveTurn(ctx) {
		curReading = c.fallbackReadings(c.fallback.clock(), nil)(acct, cur.Model, b.MoveAtPercent)
		if fallback.Full(curReading, b.MoveAtPercent) {
			// Verify live before switching away: the account may have refilled
			// since its last cached reading or out mark.
			curReading, _ = checks.read(acct, cur.Model, b.MoveAtPercent)
		}
	} else {
		// A fresh `crush run` process starts with no cached usage readings; check
		// the current account's live usage before deciding whether to move off it.
		curReading, _ = checks.read(acct, cur.Model, b.MoveAtPercent)
	}
	if !fallback.Full(curReading, b.MoveAtPercent) {
		return
	}
	c.applyFallbackWithChecks(ctx, sessionID, route, false, false, false, checks)
}

// nonInteractiveFallbackMoves bounds fallback moves inside one `crush run`.
const nonInteractiveFallbackMoves = 6

// nonInteractiveFallback synchronously follows the fallback order when a
// non-interactive turn hits a usage limit or sign-in rejection, switching
// accounts/models, redeeming refills, or waiting before returning true so the
// caller continues the session in place.
func (c *coordinator) nonInteractiveFallback(ctx context.Context, sessionID string, start, cur config.SelectedModel, err error) bool {
	if agyNeedsSignIn(err) {
		b, line, ok := c.nextAfterSignIn(ctx, start, cur)
		if !ok {
			return false
		}
		if err := c.switchModel(ctx, sessionID, fallback.Model(b)); err != nil {
			slog.Warn("Could not switch after AGY requested sign-in", "error", err)
			return false
		}
		c.fallbackSwitchNotice(ctx, sessionID, line, true)
		return true
	}
	if !isUsageLimit(err) {
		return false
	}
	route := c.fallbackRoute(start, cur, nil)
	if route.at < 0 {
		return false
	}
	cfg := c.cfg.Config()
	from := fallback.Account{Kind: c.providerKind(cur.Provider), ID: cur.Account}
	c.markOut(from, cur.Model, err, c.fallback.clock())
	capacity := isCapacityError(err)
	stopped := errors.Is(err, ErrAccountBlocked)
	noRefill := map[fallback.Account]bool{}
	if capacity || stopped {
		noRefill[from] = true
	}
	why := "ran out"
	if stopped {
		why = "hit its stop rule"
	}
	for ctx.Err() == nil {
		act := c.decide(ctx, route, nil, noRefill)
		if ctx.Err() != nil {
			return false
		}
		switch act.Kind {
		case fallback.Switch:
			b := route.Blocks[act.Block]
			to := fallback.BlockAccount(b, c.providerKind)
			if err := c.switchModel(ctx, sessionID, fallback.Model(b)); err != nil {
				slog.Warn("The fallback order could not switch the model", "error", err)
				return false
			}
			line := fmt.Sprintf("Switched to %s · %s: %s %s.", accounts.Label(cfg, to.Kind, to.ID), c.modelName(b.Provider, b.Model), accounts.Label(cfg, from.Kind, from.ID), why)
			if capacity {
				line = fmt.Sprintf("Switched to %s · %s: %s is at capacity.", accounts.Label(cfg, to.Kind, to.ID), c.modelName(b.Provider, b.Model), c.modelName(cur.Provider, cur.Model))
			}
			c.fallbackSwitchNotice(ctx, sessionID, line, true)
			return true
		case fallback.Refill:
			if act.Account.Kind != config.TypeCodexCLI {
				return false
			}
			outcome, rerr := cliagent.ConsumeRefill(ctx, act.Account.ID)
			if rerr != nil || (outcome != "reset" && outcome != "alreadyRedeemed") {
				noRefill[act.Account] = true
				continue
			}
			c.refilled(act.Account)
			noRefill[act.Account] = true
			line := fmt.Sprintf("Used a free refill on %s.", accounts.Label(cfg, act.Account.Kind, act.Account.ID))
			if act.Block != route.at {
				b := route.Blocks[act.Block]
				checked := route.first(b)
				if next := c.decide(ctx, checked, nil, noRefill); ctx.Err() != nil || next.Kind != fallback.Switch || next.Block != checked.preferred[0] {
					continue
				}
				if err := c.switchModel(ctx, sessionID, fallback.Model(b)); err != nil {
					return false
				}
				line = fmt.Sprintf("Used a free refill on %s and switched to it.", accounts.Label(cfg, act.Account.Kind, act.Account.ID))
			}
			c.fallbackSwitchNotice(ctx, sessionID, line, true)
			return true
		case fallback.Wait:
			b := route.Blocks[act.Block]
			to := fallback.BlockAccount(b, c.providerKind)
			wait := act.Until.Sub(c.fallback.clock())
			if !allowNonInteractiveWait(route, c.providerKind, to, wait) {
				return false
			}
			atTime := act.Until.Add(limitRetryDelay)
			c.fallbackNotice(ctx, sessionID, fmt.Sprintf("%s %s. Waiting for %s to refill at %s.", accounts.Label(cfg, from.Kind, from.ID), why, accounts.Label(cfg, to.Kind, to.ID), atTime.Local().Format("3:04 PM")))
			if delay := atTime.Sub(c.fallback.clock()); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false
				case <-timer.C:
				}
			}
			route = route.first(b)
			continue
		}
		return false
	}
	return false
}

// queuedNonInteractiveFallback runs the synchronous non-interactive fallback
// path for a queued non-interactive turn drained outside coordinator.runTurn,
// returning refreshed model settings for the retry call when a switch succeeds.
func (c *coordinator) queuedNonInteractiveFallback(ctx context.Context, sessionID string, start, cur config.SelectedModel, err error) (SessionAgentCall, bool) {
	if !c.nonInteractiveFallback(ctx, sessionID, start, cur, err) {
		return SessionAgentCall{}, false
	}
	agent, agentName := c.activeAgent()
	if uerr := c.updateAgentModels(ctx, agent, agentName); uerr != nil {
		slog.Warn("Could not update models after queued non-interactive fallback", "error", uerr)
		return SessionAgentCall{}, false
	}
	nextModel, merr := agent.ChatModel(ctx, sessionID)
	if merr != nil {
		slog.Warn("Could not read model after queued non-interactive fallback", "error", merr)
		return SessionAgentCall{}, false
	}
	nextCall, serr := c.turnModelSettings(ctx, nextModel)
	if serr != nil {
		slog.Warn("Could not build model settings after queued non-interactive fallback", "error", serr)
		return SessionAgentCall{}, false
	}
	nextCall.model = nextModel
	injectOpenrouterSessionID(nextCall.ProviderOptions, sessionID)
	return nextCall, true
}

// allowNonInteractiveWait reports whether the user's saved fallback order has an
// explicit wait block for to that permits waiting for wait. Without one, a
// non-interactive `crush run` fails fast on the usage limit instead of sleeping
// for hours until an external timeout kills it.
func allowNonInteractiveWait(route fallbackRoute, kindOf fallback.KindOf, to fallback.Account, wait time.Duration) bool {
	for _, b := range route.Blocks[:route.saved] {
		if b.Type != config.FallbackWait || fallback.BlockAccount(b, kindOf) != to {
			continue
		}
		if b.MaxWaitMinutes > 0 && wait > time.Duration(b.MaxWaitMinutes)*time.Minute {
			continue
		}
		return true
	}
	return false
}

// A queued turn can finish after its original caller returned, including
// inside another turn's compaction. Carry its recovery decision back so
// the outer turn cannot switch accounts or schedule a second continuation.
type recoveredAccountError struct{ error }

func (e recoveredAccountError) Unwrap() error { return e.error }

func (c *coordinator) handleAccountError(ctx context.Context, sessionID string, model config.SelectedModel, err error) bool {
	if err == nil || errors.As(err, new(recoveredAccountError)) {
		return false
	}
	defer c.beginFallbackCheck(sessionID)()
	if c.fallbackOnOutModel(ctx, sessionID, model, err) {
		return true
	}
	at := c.planLimitRetry(sessionID, err)
	if at.IsZero() {
		return false
	}
	if c.interactiveTurn(ctx) && fallbackHolds(c.cfg, model) {
		c.fallbackNotice(ctx, sessionID, "Nothing in the fallback order has room. "+limitRetryNote(at))
	}
	return true
}

// fallbackOnOut handles a turn that ran out of usage on the chat's saved
// model; callers that know the exact model that ran use fallbackOnOutModel.
func (c *coordinator) fallbackOnOut(ctx context.Context, sessionID string, err error) bool {
	return c.fallbackOnOutModel(ctx, sessionID, config.SelectedModel{}, err)
}

// fallbackOnOutModel handles a turn that ran out of usage on ran (the model
// that actually ran, or the chat's saved model when unset). It reports
// whether the order took the chat; when it did not, the plain reset retry
// applies.
func (c *coordinator) fallbackOnOutModel(ctx context.Context, sessionID string, ran config.SelectedModel, err error) bool {
	needsSignIn := agyNeedsSignIn(err)
	if !c.interactiveTurn(ctx) || (!needsSignIn && !isUsageLimit(err)) {
		return false
	}
	saved, hasSaved := c.chatSelection(ctx, sessionID)
	cur := ran
	if cur.Provider == "" || cur.Model == "" {
		if !hasSaved {
			return false
		}
		cur = saved
	}
	switchedAway := hasSaved && (saved.Provider != cur.Provider || saved.Model != cur.Model || saved.Account != cur.Account)
	if needsSignIn {
		if switchedAway {
			return true
		}
		b, line, ok := c.nextAfterSignIn(ctx, cur, cur)
		if !ok {
			return false
		}
		if err := c.switchModel(ctx, sessionID, fallback.Model(b)); err != nil {
			slog.Warn("Could not switch after AGY requested sign-in", "error", err)
			return false
		}
		c.fallbackSwitchNotice(ctx, sessionID, line, true)
		c.continueChat(sessionID, c.fallback.clock())
		return true
	}
	route := c.fallbackRoute(cur, cur, nil)
	if route.at < 0 {
		return false
	}
	c.markOut(fallback.Account{Kind: c.providerKind(cur.Provider), ID: cur.Account}, cur.Model, err, c.fallback.clock())
	if switchedAway {
		return true
	}
	return c.applyFallbackWithChecks(ctx, sessionID, route, true, isCapacityError(err), errors.Is(err, ErrAccountBlocked), nil)
}

// applyFallback runs a checked decision, reconsidering the list if a refill fails.
func (c *coordinator) applyFallback(ctx context.Context, sessionID string, order fallbackRoute, resume bool) bool {
	return c.applyFallbackReason(ctx, sessionID, order, resume, false)
}

func (c *coordinator) applyFallbackReason(ctx context.Context, sessionID string, order fallbackRoute, resume, capacity bool) bool {
	return c.applyFallbackWithChecks(ctx, sessionID, order, resume, capacity, false, nil)
}

func (c *coordinator) applyFallbackWithChecks(ctx context.Context, sessionID string, order fallbackRoute, resume, capacity, stopped bool, checks *fallbackChecks) bool {
	noRefill := map[fallback.Account]bool{}
	at := order.at
	cfg := c.cfg.Config()
	now := c.fallback.clock()
	from := fallback.BlockAccount(order.Blocks[at], c.providerKind)
	if capacity || stopped {
		noRefill[from] = true
	}
	why := "it ran out"
	if !resume {
		why = "by the fallback order"
	} else if capacity {
		why = "is at capacity"
	} else if stopped {
		why = "hit its stop rule"
	}
	for ctx.Err() == nil {
		var ret *fallback.Return
		if !resume {
			ret = c.chatReturn(sessionID)
		}
		act := c.decideWithChecks(ctx, order, ret, noRefill, checks)
		checks = nil
		if ctx.Err() != nil || (c.tasks != nil && c.tasks.isClosing()) || (!resume && act.Kind == fallback.Wait) {
			return false
		}
		switch act.Kind {
		case fallback.Switch:
			b := order.Blocks[act.Block]
			to := fallback.BlockAccount(b, c.providerKind)
			c.fallback.mu.Lock()
			switch ret := c.fallback.ret[sessionID]; {
			case act.Return != nil:
				if c.fallback.ret == nil {
					c.fallback.ret = map[string]*fallback.Return{}
				}
				c.fallback.ret[sessionID] = act.Return
			case ret != nil && ret.Block == act.Block:
				delete(c.fallback.ret, sessionID)
			}
			c.fallback.mu.Unlock()
			c.saveFallbackMemory()
			if err := c.switchModel(ctx, sessionID, fallback.Model(b)); err != nil {
				slog.Warn("The fallback order could not switch the model", "error", err)
				return false
			}
			line := fmt.Sprintf("Switched to %s · %s: %s %s.", accounts.Label(cfg, to.Kind, to.ID), c.modelName(b.Provider, b.Model), accounts.Label(cfg, from.Kind, from.ID), why)
			if !resume {
				line = fmt.Sprintf("Switched to %s · %s by the fallback order.", accounts.Label(cfg, to.Kind, to.ID), c.modelName(b.Provider, b.Model))
			} else if capacity {
				line = fmt.Sprintf("Switched to %s · %s: %s is at capacity.", accounts.Label(cfg, to.Kind, to.ID), c.modelName(b.Provider, b.Model), c.modelName(order.Blocks[at].Provider, order.Blocks[at].Model))
			}
			if act.Return != nil {
				line += fmt.Sprintf(" Back to %s once it refills at %s.", accounts.Label(cfg, from.Kind, from.ID), act.Return.At.Local().Format("3:04 PM"))
			}
			c.fallbackSwitchNotice(ctx, sessionID, line, resume)
			if resume {
				c.continueChat(sessionID, now)
			}
			return true
		case fallback.Wait:
			b := order.Blocks[act.Block]
			to := fallback.BlockAccount(b, c.providerKind)
			atTime := act.Until.Add(limitRetryDelay)
			waitLine := fmt.Sprintf("%s %s. Waiting for %s to refill. %s", accounts.Label(cfg, from.Kind, from.ID), why, accounts.Label(cfg, to.Kind, to.ID), limitRetryNote(atTime))
			if capacity && act.Block == at {
				waitLine = fmt.Sprintf("%s is at capacity. Waiting to try again. %s", c.modelName(order.Blocks[at].Provider, order.Blocks[at].Model), limitRetryNote(atTime))
			}
			c.fallbackNotice(ctx, sessionID, waitLine)
			c.planWait(savedWait{
				SessionID: sessionID, At: atTime, Kind: waitKindFallback,
				Provider: b.Provider, Model: b.Model, Account: b.Account,
			}, func() {
				c.waitForRoom(context.Background(), sessionID, order, b)
			})
			return true
		case fallback.Refill:
			if act.Account.Kind != config.TypeCodexCLI {
				return false
			}
			outcome, err := cliagent.ConsumeRefill(ctx, act.Account.ID)
			if err != nil || (outcome != "reset" && outcome != "alreadyRedeemed") {
				slog.Info("A free refill was not used", "account", act.Account.ID, "outcome", outcome, "error", err)
				noRefill[act.Account] = true
				continue
			}
			c.refilled(act.Account)
			line := fmt.Sprintf("Used a free refill on %s.", accounts.Label(cfg, act.Account.Kind, act.Account.ID))
			if act.Block != at {
				b := order.Blocks[act.Block]
				noRefill[act.Account] = true
				checked := order.first(b)
				if next := c.decide(ctx, checked, nil, noRefill); ctx.Err() != nil || next.Kind != fallback.Switch || next.Block != checked.preferred[0] {
					continue
				}
				if err := c.switchModel(ctx, sessionID, fallback.Model(b)); err != nil {
					return false
				}
				line = fmt.Sprintf("Used a free refill on %s and switched to it.", accounts.Label(cfg, act.Account.Kind, act.Account.ID))
			}
			c.fallbackSwitchNotice(ctx, sessionID, line, resume)
			if resume {
				c.continueChat(sessionID, now)
			}
			return true
		}
		return false
	}
	return false
}

// switchModel moves the chat to m. Only that chat's own model changes
// (owner, 2026-10-24: every chat owns its model); the chat's update tells
// the apps.
func (c *coordinator) switchModel(ctx context.Context, sessionID string, m config.SelectedModel) error {
	cur, _ := c.chatSelection(ctx, sessionID)
	if cur.Provider == m.Provider && cur.Model == m.Model && cur.Account == m.Account && (m.ReasoningEffort == "" || cur.ReasoningEffort == m.ReasoningEffort) {
		return nil
	}
	next := cur
	// The picked model stays the chat's start, so its list still applies.
	next.ChosenProvider, next.ChosenModel = fallback.Chosen(cur)
	next.Provider, next.Model, next.Account = m.Provider, m.Model, m.Account
	if next.ChosenProvider == next.Provider && next.ChosenModel == next.Model {
		next.ChosenProvider, next.ChosenModel = "", ""
	}
	if m.ReasoningEffort != "" {
		next.ReasoningEffort = m.ReasoningEffort
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	_, err = c.sessions.SetModel(context.WithoutCancel(ctx), sessionID, data)
	return err
}

func (c *coordinator) modelName(provider, model string) string {
	if m := c.cfg.Config().GetModel(provider, model); m != nil && m.Name != "" {
		return m.Name
	}
	return model
}

// fallbackNotice adds a line to the chat that never reaches the model.
func (c *coordinator) fallbackNotice(ctx context.Context, sessionID, text string) {
	if c.messages == nil {
		return
	}
	_, _ = c.messages.Create(context.WithoutCancel(ctx), sessionID, message.CreateMessageParams{
		Role:  message.System,
		Parts: []message.ContentPart{message.TextContent{Text: text}},
	})
}

// fallbackSwitchNotice adds a line saying the chat moved to another model,
// marked so the desktop's seamless switching can hide it. cutOff also marks
// the error on the reply the move cut short.
func (c *coordinator) fallbackSwitchNotice(ctx context.Context, sessionID, text string, cutOff bool) {
	if c.messages == nil {
		return
	}
	if cutOff {
		c.markCutOffReply(ctx, sessionID)
	}
	_, _ = c.messages.Create(context.WithoutCancel(ctx), sessionID, message.CreateMessageParams{
		Role:  message.System,
		Parts: []message.ContentPart{message.TextContent{Text: text, Fallback: true}},
	})
}

// markCutOffReply marks the chat's newest reply, when it ended in an error
// the fallback order can recover from (FallbackPending), as recovered by a
// model switch. Other errors are never hidden.
func (c *coordinator) markCutOffReply(ctx context.Context, sessionID string) {
	ctx = context.WithoutCancel(ctx)
	last, err := c.messages.GetLastAssistantMessage(ctx, sessionID)
	if err != nil {
		return
	}
	_ = c.messages.Flush(ctx, last.ID)
	if last, err = c.messages.Get(ctx, last.ID); err != nil {
		return
	}
	for i, part := range last.Parts {
		if f, ok := part.(message.Finish); ok && f.Reason == message.FinishReasonError && f.FallbackPending && !f.Fallback {
			f.Fallback = true
			last.Parts[i] = f
			if err := c.messages.Update(ctx, last); err != nil {
				slog.Warn("Could not mark a reply cut short by a model switch", "error", err)
			}
			return
		}
	}
}

// waitForRoom sends the chat to block b once its account has room, asking
// the order again first when it still has none.
func (c *coordinator) waitForRoom(ctx context.Context, sessionID string, order fallbackRoute, b config.FallbackBlock) {
	if c.tasks != nil && c.tasks.isClosing() {
		return
	}
	c.applyFallback(ctx, sessionID, order.first(b), true)
}

// continueChat sends the chat "continue" once its cut-short turn is over.
func (c *coordinator) continueChat(sessionID string, now time.Time) {
	c.planWait(savedWait{SessionID: sessionID, At: now, Kind: waitKindContinue}, func() { c.sendContinue(sessionID, true) })
}

// sendContinue sends the chat "continue"; afterSwitch marks it as the
// fallback order's continue after a model switch.
func (c *coordinator) sendContinue(sessionID string, afterSwitch bool) {
	c.fallback.mu.Lock()
	send := c.fallback.send
	c.fallback.mu.Unlock()
	if send != nil {
		send(sessionID)
		return
	}
	if c.tasks != nil && c.tasks.isClosing() {
		return
	}
	ctx := context.Background()
	if afterSwitch {
		ctx = message.WithFallbackContinue(ctx)
	}
	if _, err := c.Run(ctx, sessionID, limitRetryPrompt); err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("Continuing a chat after a fallback move failed", "session_id", sessionID, "error", err)
	}
}
