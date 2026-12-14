// Shared fallback choices for chats and their workers.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/accounts"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
)

// Extra candidates follow the saved blocks in memory so saved wait and
// return positions always refer to the same list entries.
type fallbackRoute struct {
	config.FallbackOrder
	saved     int
	at        int
	preferred []int
}

func modelBlock(m config.SelectedModel) config.FallbackBlock {
	return config.FallbackBlock{Type: config.FallbackUse, Provider: m.Provider, Model: m.Model, Account: m.Account, Effort: m.ReasoningEffort}
}

// first puts a wait or refill destination through the same usage ranking
// as an ordinary move, including when that destination is the current account.
func (r fallbackRoute) first(b config.FallbackBlock) fallbackRoute {
	r.preferred = append([]int{len(r.Blocks)}, r.preferred...)
	r.Blocks = append(slices.Clip(r.Blocks), b)
	return r
}

func hasOwnFallbackList(settings config.FallbackOrder, provider, model string) bool {
	return slices.ContainsFunc(settings.Lists, func(l config.FallbackList) bool {
		return l.Provider == provider && l.Model == model && len(l.Blocks) > 0
	})
}

func (c *coordinator) fallbackRoute(start, cur config.SelectedModel, parent *string) fallbackRoute {
	// Pick up newly added accounts or updated fallback settings immediately
	// without waiting for the background config watcher.
	if c.cfg != nil && c.cfg.ChangedOnDisk() {
		if err := c.cfg.ReloadFromDisk(context.Background()); err != nil {
			slog.Debug("Could not reload config before fallback decision", "error", err)
		}
	}
	cfg := c.cfg.Config()
	// A global retry list must never move a protected request outside TrustedRouter.
	chosen, _ := fallback.Chosen(start)
	for _, id := range []string{chosen, cur.Provider} {
		var pc config.ProviderConfig
		if cfg.Providers != nil {
			pc, _ = cfg.Providers.Get(id)
		}
		pc.ID = id
		if config.IsTrustedRouterProvider(pc) {
			return fallbackRoute{at: -1}
		}
	}
	var r fallbackRoute
	kind := c.providerKind(cur.Provider)
	var same, sameModel, hasFallback bool
	if cfg.Options != nil && cfg.Options.Fallback != nil {
		settings := cfg.Options.Fallback
		provider, model := fallback.Chosen(start)
		if settings.On {
			r.FallbackOrder = fallback.Keep(fallback.For(*settings, provider, model), c.providerKind, cur, provider, model)
			hasFallback = hasOwnFallbackList(*settings, provider, model) || fallback.Position(r.FallbackOrder, c.providerKind, cur) >= 0
		}
		sameModel = cfg.Options.FallbackSameModel
		if sameModel && len(r.Blocks) > 0 {
			kept := make([]config.FallbackBlock, 0, len(r.Blocks))
			for _, b := range r.Blocks {
				switch b.Type {
				case config.FallbackUse:
					if b.Provider == cur.Provider && b.Model == cur.Model {
						b.Effort = ""
						kept = append(kept, b)
					}
				case config.FallbackWait, config.FallbackRefill:
					if fallback.BlockAccount(b, c.providerKind).Kind == kind {
						kept = append(kept, b)
					}
				}
			}
			r.Blocks = kept
		}
		same = !hasFallback && settings.AccountsFirst && config.HasAccounts(kind) && len(cfg.Accounts(kind)) > 0
	}
	if hasFallback {
		parent = nil
	}
	r.saved = len(r.Blocks)
	r.at = fallback.Position(r.FallbackOrder, c.providerKind, cur)
	if !same && parent == nil && !((sameModel || hasFallback) && r.saved > 0 && r.at < 0) {
		return r
	}
	r.Blocks = slices.Clone(r.Blocks)
	if r.at < 0 {
		r.at = len(r.Blocks)
		r.Blocks = append(r.Blocks, modelBlock(cur))
	}
	add := func(id string) {
		b := modelBlock(cur)
		b.Account = id
		// Respect the threshold on an explicitly listed destination.
		for _, saved := range r.Blocks[:r.saved] {
			if saved.Type == config.FallbackUse && saved.Provider == cur.Provider && saved.Model == cur.Model && saved.Account == id {
				b.MoveAtPercent = saved.MoveAtPercent
				break
			}
		}
		r.preferred = append(r.preferred, len(r.Blocks))
		r.Blocks = append(r.Blocks, b)
	}
	if parent != nil {
		add(*parent)
	}
	if same {
		for _, id := range accounts.OrderedIDs(cfg, kind) {
			if id != cur.Account && (parent == nil || id != *parent) {
				add(id)
			}
		}
	}
	return r
}

// One live usage lookup per account per decision. Never guesses or sends a
// hidden probe: a tool with a usage meter must confirm room live before a
// switch (owner, 2026-12-06).
type fallbackChecks struct {
	c     *coordinator
	ctx   context.Context
	mu    sync.Mutex
	calls map[fallback.Account]*fallbackCheckCall
}

type fallbackCheckCall struct {
	done chan struct{}
	err  error
}

var (
	errSignedOut          = errors.New("account is signed out")
	agyFallbackRetryDelay = 500 * time.Millisecond
)

func (c *coordinator) checks(ctx context.Context) *fallbackChecks {
	return &fallbackChecks{c: c, ctx: ctx, calls: make(map[fallback.Account]*fallbackCheckCall)}
}

func (f *fallbackChecks) fetch(ctx context.Context, a fallback.Account) error {
	switch {
	case a.Kind == "", a.Kind != config.TypeAGYCLI && config.HasAccounts(a.Kind) && !accounts.SignedIn(a.Kind, a.ID):
		return errSignedOut
	case (a.Kind == config.TypeOpenCodeCLI || a.Kind == config.TypeOpenCodeZenCLI || a.Kind == config.TypeCommandCodeCLI) && !cliagent.SignedIn(a.Kind):
		return errSignedOut
	default:
		readOnce := func() error {
			readCtx, cancel := context.WithTimeout(ctx, fallbackReadyTimeout)
			defer cancel()
			return cliagent.ReadAccountLimitsNow(readCtx, a.Kind, a.ID)
		}
		err := readOnce()
		if err != nil && a.Kind == config.TypeAGYCLI && !errors.Is(err, cliagent.ErrAGYSignedOut) && !errors.Is(err, cliagent.ErrAGYNoLimits) && !errors.Is(err, cliagent.ErrNoUsageSource) && ctx.Err() == nil {
			if agyFallbackRetryDelay > 0 {
				timer := time.NewTimer(agyFallbackRetryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
			err = readOnce()
		}
		return err
	}
}

func (f *fallbackChecks) start(ctx context.Context, a fallback.Account) *fallbackCheckCall {
	f.mu.Lock()
	if call, ok := f.calls[a]; ok {
		f.mu.Unlock()
		return call
	}
	call := &fallbackCheckCall{done: make(chan struct{})}
	f.calls[a] = call
	f.mu.Unlock()
	go func() {
		call.err = f.fetch(ctx, a)
		close(call.done)
	}()
	return call
}

// prefetch starts live usage checks concurrently for independent AGY
// accounts so a multi-account handoff takes one probe round-trip instead of
// waiting through every exhausted account in sequence.
func (f *fallbackChecks) prefetch(ctx context.Context, accts []fallback.Account) {
	if len(accts) < 2 {
		return
	}
	seen := make(map[fallback.Account]bool, len(accts))
	for _, a := range accts {
		if a.Kind != config.TypeAGYCLI || seen[a] {
			continue
		}
		seen[a] = true
		f.start(ctx, a)
	}
}

func (f *fallbackChecks) read(a fallback.Account, model string, moveAt float64) (fallback.Reading, error) {
	call := f.start(f.ctx, a)
	select {
	case <-call.done:
	case <-f.ctx.Done():
		return fallback.Reading{Known: true, Used: 100}, f.ctx.Err()
	}
	err := call.err
	if errors.Is(err, cliagent.ErrAGYSignedOut) || err == errSignedOut || f.ctx.Err() != nil {
		return fallback.Reading{Known: true, Used: 100}, err
	}
	r := f.c.fallbackReadings(f.c.fallback.clock(), nil)(a, model, moveAt)
	if errors.Is(err, cliagent.ErrNoUsageSource) {
		// Pay-per-use API providers have no usage meter; allow them unless a
		// real turn refusal currently marks them out.
		if r.Known {
			return r, err
		}
		return fallback.Reading{Known: true}, nil
	}
	if errors.Is(err, cliagent.ErrAGYNoLimits) {
		// Paid-credits AGY accounts report no quota bars; allow fallback only
		// when paid credits are enabled and no turn refusal marks them out.
		if f.c.fallbackUseCredits() && moveAt <= 0 {
			if r.Known {
				return r, err
			}
			return fallback.Reading{Known: true, Used: 99}, nil
		}
		r.Known, r.Used = true, 100
		return r, err
	}
	if err != nil || !r.Known {
		// Unverified usage: preserve any known OpenAt for wait scheduling, but
		// treat the account as full so fallback never switches blindly.
		r.Known, r.Used = true, 100
	}
	return r, err
}

func (f *fallbackChecks) reading() fallback.Readings {
	return func(a fallback.Account, model string, moveAt float64) fallback.Reading {
		r, _ := f.read(a, model, moveAt)
		return r
	}
}

func (c *coordinator) decide(ctx context.Context, route fallbackRoute, ret *fallback.Return, noRefill map[fallback.Account]bool) fallback.Action {
	return c.decideWithChecks(ctx, route, ret, noRefill, nil)
}

func (c *coordinator) decideWithChecks(ctx context.Context, route fallbackRoute, ret *fallback.Return, noRefill map[fallback.Account]bool, checks *fallbackChecks) fallback.Action {
	at := route.at
	from := route.Blocks[at]
	acct := fallback.BlockAccount(from, c.providerKind)
	saved := route.FallbackOrder
	saved.Blocks = saved.Blocks[:route.saved]
	if checks == nil {
		checks = c.checks(ctx)
	}
	prefetchCtx, cancelPrefetch := context.WithCancel(ctx)
	defer cancelPrefetch()
	var agyCandidates []fallback.Account
	for _, i := range route.preferred {
		a := fallback.BlockAccount(route.Blocks[i], c.providerKind)
		if a.Kind == config.TypeAGYCLI {
			agyCandidates = append(agyCandidates, a)
		}
	}
	for i, b := range saved.Blocks {
		if i == at || b.Type != config.FallbackUse {
			continue
		}
		a := fallback.BlockAccount(b, c.providerKind)
		if a.Kind == config.TypeAGYCLI && (a != acct || b.Model != from.Model) {
			agyCandidates = append(agyCandidates, a)
		}
	}
	checks.prefetch(prefetchCtx, agyCandidates)
	now := c.fallback.clock()
	current := c.fallbackReadings(now, nil)(acct, from.Model, from.MoveAtPercent)
	fresh := checks.reading()
	read := func(a fallback.Account, model string, moveAt float64) fallback.Reading {
		if a == acct && model == from.Model {
			return current
		}
		return fresh(a, model, moveAt)
	}
	for _, i := range route.preferred {
		b := route.Blocks[i]
		if !fallback.Full(fresh(fallback.BlockAccount(b, c.providerKind), b.Model, b.MoveAtPercent), b.MoveAtPercent) {
			return fallback.Action{Kind: fallback.Switch, Block: i}
		}
	}
	if ret != nil && ret.Block >= 0 && ret.Block < route.saved && ret.Block != at && !now.Before(ret.At) {
		b := saved.Blocks[ret.Block]
		if b.Type == config.FallbackUse && !b.KeepModel && !fallback.Full(read(fallback.BlockAccount(b, c.providerKind), b.Model, b.MoveAtPercent), b.MoveAtPercent) {
			return fallback.Action{Kind: fallback.Switch, Block: ret.Block}
		}
	}
	var act fallback.Action
	if at < route.saved {
		act = fallback.OnOut(saved, c.providerKind, at, read, now, noRefill)
	} else {
		act = fallback.FromStart(saved, c.providerKind, read, now, noRefill)
	}
	if act.Kind == fallback.Stay && len(route.preferred) > 0 {
		act = soonestResetWait(route, at, current, read, c.providerKind, now)
	}
	return act
}

// soonestResetWait picks the earliest known reset across the current account
// and same-provider preferred accounts when no saved fallback blocks exist and
// every candidate is full. Prefers the current account on a tie.
func soonestResetWait(route fallbackRoute, at int, current fallback.Reading, read fallback.Readings, kindOf fallback.KindOf, now time.Time) fallback.Action {
	best := fallback.Action{Kind: fallback.Stay}
	consider := func(idx int, r fallback.Reading) {
		if !r.OpenAt.After(now) {
			return
		}
		if best.Kind == fallback.Stay || r.OpenAt.Before(best.Until) || (idx == at && r.OpenAt.Equal(best.Until)) {
			best = fallback.Action{Kind: fallback.Wait, Block: idx, Until: r.OpenAt}
		}
	}
	consider(at, current)
	for _, i := range route.preferred {
		b := route.Blocks[i]
		consider(i, read(fallback.BlockAccount(b, kindOf), b.Model, b.MoveAtPercent))
	}
	return best
}

const fallbackReadyTimeout = 25 * time.Second
