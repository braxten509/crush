// Shared fallback choices for chats and their workers.
package agent

import (
	"context"
	"errors"
	"slices"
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
	cfg := c.cfg.Config()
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

// One usage lookup per account per decision. A failed lookup can keep a
// known limit, but cannot confirm that a candidate has room.
type fallbackChecks struct {
	c       *coordinator
	ctx     context.Context
	results map[fallback.Account]error
	probes  map[outKey]bool
}

var errSignedOut = errors.New("account is signed out")

func (c *coordinator) checks(ctx context.Context) *fallbackChecks {
	return &fallbackChecks{c: c, ctx: ctx, results: make(map[fallback.Account]error), probes: make(map[outKey]bool)}
}

func (f *fallbackChecks) read(a fallback.Account, model string, moveAt float64) (fallback.Reading, error) {
	err, ok := f.results[a]
	if !ok {
		switch {
		case a.Kind == "", a.Kind != config.TypeAGYCLI && config.HasAccounts(a.Kind) && !accounts.SignedIn(a.Kind, a.ID):
			err = errSignedOut
		case (a.Kind == config.TypeOpenCodeCLI || a.Kind == config.TypeOpenCodeZenCLI) && !cliagent.SignedIn(a.Kind):
			err = errSignedOut
		default:
			ctx, cancel := context.WithTimeout(f.ctx, fallbackReadyTimeout)
			err = cliagent.ReadAccountLimitsNow(ctx, a.Kind, a.ID)
			cancel()
		}
		f.results[a] = err
	}
	r := f.c.fallbackReadings(f.c.fallback.clock(), nil)(a, model, moveAt)
	if errors.Is(err, cliagent.ErrAGYSignedOut) || err == errSignedOut || f.ctx.Err() != nil {
		return fallback.Reading{Known: true, Used: 100}, err
	}
	if a.Kind == config.TypeAGYCLI && (err != nil || !r.Known) {
		// A model probe can confirm that a turn works, but cannot measure
		// a user-defined usage threshold. Keep actual refusals in force.
		if (moveAt > 0 && moveAt < 100) || f.activeRefusal(a, model) {
			r.Known, r.Used = true, 100
		} else {
			r.Known = false
		}
		return r, err
	}
	if err != nil && !fallback.Full(r, moveAt) {
		r.Known = false
	}
	return r, err
}

// activeRefusal checks the failures of real turns independently of cached
// usage numbers, which may be stale after a failed AGY refresh.
func (f *fallbackChecks) activeRefusal(a fallback.Account, model string) bool {
	now := f.c.fallback.clock()
	f.c.fallback.mu.Lock()
	defer f.c.fallback.mu.Unlock()
	for key, mark := range f.c.fallback.out {
		if key.acct == a && now.Before(mark.until) &&
			(key.model == "" || cliagent.SameLimitModel(a.Kind, a.ID, key.model, model)) {
			return true
		}
	}
	return false
}

// Unknown accounts enter only the last pass. For CLIs with a working
// usage meter, keep the existing quiet probe as a last resort.
func (f *fallbackChecks) reading(allowUnknown bool) fallback.Readings {
	return func(a fallback.Account, model string, moveAt float64) fallback.Reading {
		r, err := f.read(a, model, moveAt)
		if r.Known {
			return r
		}
		if allowUnknown && f.ctx.Err() == nil {
			key := outKey{acct: a, model: model}
			ready, probed := f.probes[key]
			if !probed {
				if a.Kind == config.TypeAGYCLI {
					ready = f.c.tryFallback(f.ctx, a, model)
				} else {
					ready = err == nil || errors.Is(err, cliagent.ErrNoUsageSource) || f.c.tryFallback(f.ctx, a, model)
				}
				f.probes[key] = ready
			}
			if ready {
				return fallback.Reading{Known: true}
			}
		}
		return fallback.Reading{Known: true, Used: 100}
	}
}

func (c *coordinator) decide(ctx context.Context, route fallbackRoute, ret *fallback.Return, noRefill map[fallback.Account]bool) fallback.Action {
	at := route.at
	from := route.Blocks[at]
	acct := fallback.BlockAccount(from, c.providerKind)
	saved := route.FallbackOrder
	saved.Blocks = saved.Blocks[:route.saved]
	checks := c.checks(ctx)
	now := c.fallback.clock()
	current := c.fallbackReadings(now, nil)(acct, from.Model, from.MoveAtPercent)
	var act fallback.Action
	for _, last := range []bool{false, true} {
		fresh := checks.reading(last)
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
		if at < route.saved {
			act = fallback.OnOut(saved, c.providerKind, at, read, now, noRefill)
		} else {
			act = fallback.FromStart(saved, c.providerKind, read, now, noRefill)
		}
		if act.Kind == fallback.Switch || act.Kind == fallback.Refill {
			return act
		}
	}
	return act
}

func (c *coordinator) tryFallback(ctx context.Context, a fallback.Account, model string) bool {
	try := c.fallback.try
	if try == nil {
		try = cliagent.TryAccount
	}
	err := try(ctx, a.Kind, a.ID, model)
	if isUsageLimit(err) {
		c.markOut(a, model, err, c.fallback.clock())
	}
	return err == nil
}

const fallbackReadyTimeout = 25 * time.Second
