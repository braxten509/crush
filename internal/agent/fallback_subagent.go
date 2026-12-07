package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/accounts"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
)

// Sub-agents follow the fallback order too (owner, 2026-10-21): the model a
// sub-agent was started on picks the list, as the model the user picked does
// for a chat. When its run ends on a usage limit, the list says where it
// goes; it then continues its own child session there.

// subAgentFallbackMoves bounds the moves of one sub-agent run.
const subAgentFallbackMoves = 6

// subAgentNext is where a sub-agent goes after its account ran out: a new
// agent on the block's model, or ok false when the order does not take it.
type subAgentNext struct {
	sub      SessionAgent
	model    Model
	provider config.ProviderConfig
}

// subAgentFallback asks the order of start (the model the sub-agent was
// started on) where a sub-agent on cur goes after err, and makes the agent
// there. It waits for a refill when the order says so.
func (h *taskHub) subAgentFallback(ctx context.Context, t *Task, start, cur config.SelectedModel, err error) (subAgentNext, bool) {
	c := h.c
	if agyNeedsSignIn(err) {
		b, line, ok := c.nextAfterSignIn(ctx, start, cur)
		if !ok {
			return subAgentNext{}, false
		}
		return h.subAgentOn(ctx, t, b, line)
	}
	if !isUsageLimit(err) {
		return subAgentNext{}, false
	}
	var parent *string
	if provider, ok := c.cfg.Config().Providers.Get(cur.Provider); ok {
		account := h.taskAccount(t.SessionID, provider, cur.Account)
		if account != cur.Account {
			parent = &account
		}
	}
	order := c.fallbackRoute(start, cur, parent)
	if order.at < 0 {
		return subAgentNext{}, false
	}
	cfg := c.cfg.Config()
	from := fallback.Account{Kind: c.providerKind(cur.Provider), ID: cur.Account}
	c.markOut(from, cur.Model, err, c.fallback.clock())
	stopped := errors.Is(err, ErrAccountBlocked)
	noRefill := map[fallback.Account]bool{}
	if stopped {
		noRefill[from] = true
	}
	why := "ran out"
	if stopped {
		why = "hit its stop rule"
	}
	for ctx.Err() == nil {
		act := c.decide(ctx, order, nil, noRefill)
		if ctx.Err() != nil {
			return subAgentNext{}, false
		}
		switch act.Kind {
		case fallback.Switch:
			b := order.Blocks[act.Block]
			to := fallback.BlockAccount(b, c.providerKind)
			return h.subAgentOn(ctx, t, b, fmt.Sprintf("Switched to %s · %s: %s %s.", accounts.Label(cfg, to.Kind, to.ID), c.modelName(b.Provider, b.Model), accounts.Label(cfg, from.Kind, from.ID), why))
		case fallback.Refill:
			outcome, rerr := cliagent.ConsumeRefill(ctx, act.Account.ID)
			if rerr != nil || (outcome != "reset" && outcome != "alreadyRedeemed") {
				noRefill[act.Account] = true
				continue
			}
			c.refilled(act.Account)
			noRefill[act.Account] = true
			checked := order.first(order.Blocks[act.Block])
			if next := c.decide(ctx, checked, nil, noRefill); ctx.Err() != nil || next.Kind != fallback.Switch || next.Block != checked.preferred[0] {
				continue
			}
			return h.subAgentOn(ctx, t, order.Blocks[act.Block], fmt.Sprintf("Used a free refill on %s.", accounts.Label(cfg, act.Account.Kind, act.Account.ID)))
		case fallback.Wait:
			b := order.Blocks[act.Block]
			to := fallback.BlockAccount(b, c.providerKind)
			c.fallbackNotice(ctx, t.ChildID, fmt.Sprintf("%s %s. Waiting for %s to refill at %s.", accounts.Label(cfg, from.Kind, from.ID), why, accounts.Label(cfg, to.Kind, to.ID), act.Until.Local().Format("3:04 PM")))
			timer := time.NewTimer(act.Until.Add(limitRetryDelay).Sub(c.fallback.clock()))
			select {
			case <-ctx.Done():
				timer.Stop()
				return subAgentNext{}, false
			case <-timer.C:
			}
			order = order.first(b)
			continue
		}
		return subAgentNext{}, false
	}
	return subAgentNext{}, false
}

// subAgentOn makes the agent a sub-agent continues on at block b, notes
// line in its chat and shows the new model on the task.
func (h *taskHub) subAgentOn(ctx context.Context, t *Task, b config.FallbackBlock, line string) (subAgentNext, bool) {
	provider, ok := h.c.cfg.Config().Providers.Get(b.Provider)
	if !ok {
		return subAgentNext{}, false
	}
	i := slices.IndexFunc(provider.Models, func(m catwalk.Model) bool { return m.ID == b.Model })
	if i < 0 {
		return subAgentNext{}, false
	}
	model := provider.Models[i]
	selected := fallback.Model(b)
	if selected.ReasoningEffort == "" {
		selected.ReasoningEffort = model.Reasoning.DefaultEffortLevel
	}
	sub, m, err := h.subAgent(ctx, provider, model, selected, t.ReadOnly, t.MCP, t.Dir)
	if err != nil {
		slog.Warn("The fallback order could not move a sub-agent", "task", t.ID, "error", err)
		return subAgentNext{}, false
	}
	if line != "" {
		h.c.fallbackSwitchNotice(ctx, t.ChildID, line, true)
	}
	// The worker's chat shows the model it runs on now.
	if choice, err := json.Marshal(selected); err == nil {
		if _, err := h.c.sessions.SetModel(context.WithoutCancel(ctx), t.ChildID, choice); err != nil {
			slog.Warn("Could not save a moved sub-agent's model", "task", t.ID, "error", err)
		}
	}
	h.mu.Lock()
	t.CLI, t.Model, t.Effort = taskProviderName(provider), model.ID, selected.ReasoningEffort
	t.Account = selected.Account
	snapshot := *t
	h.mu.Unlock()
	h.publish(snapshot)
	return subAgentNext{sub: sub, model: m, provider: provider}, true
}
