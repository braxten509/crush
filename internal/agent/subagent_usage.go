package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"

	"github.com/charmbracelet/crush/internal/accounts"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
)

// subAgentUsageTimeout caps the total time spent on live usage checks before
// starting a sub-agent so a slow provider never stalls `crush spawn` past its
// 30s request deadline.
var (
	subAgentUsageTimeout     = 12 * time.Second
	subAgentSingleReadBudget = 6 * time.Second
)

type subAgentAccountStatus struct {
	account   string
	allowed   bool
	confirmed bool
	reason    string
}

// checkSubAgentUsage verifies that sel's provider/model has usage left before
// starting a sub-agent. When explicitAccount is false and the chosen account
// has no usage left, it checks other signed-in accounts of the same provider
// and returns the first one with room. Unreadable meters are allowed unless
// cached or recorded limits already show the account is out.
func (c *coordinator) checkSubAgentUsage(ctx context.Context, sel config.SelectedModel, explicitAccount bool) (string, error) {
	if c == nil || c.cfg == nil || sel.Provider == "" {
		return sel.Account, nil
	}
	cfg := c.cfg.Config()
	if cfg == nil {
		return sel.Account, nil
	}
	kind := c.providerKind(sel.Provider)
	if kind == "" {
		return sel.Account, nil
	}
	liveChecks := !testing.Testing() || cliagent.LimitFetchersReplaced()

	checkCtx, cancel := context.WithTimeout(ctx, subAgentUsageTimeout)
	defer cancel()

	primary := c.checkOneSubAgentAccount(checkCtx, cfg, kind, sel.Account, sel.Model, liveChecks)
	if primary.allowed {
		return sel.Account, nil
	}
	if explicitAccount || !config.HasAccounts(kind) {
		return "", formatSubAgentUsageDenial(cfg, kind, sel, []subAgentAccountStatus{primary})
	}

	var alternates []string
	for _, id := range accounts.OrderedIDs(cfg, kind) {
		if id != sel.Account {
			alternates = append(alternates, id)
		}
	}
	if len(alternates) == 0 {
		return "", formatSubAgentUsageDenial(cfg, kind, sel, []subAgentAccountStatus{primary})
	}

	results := make([]subAgentAccountStatus, len(alternates))
	var wg sync.WaitGroup
	for i, id := range alternates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = c.checkOneSubAgentAccount(checkCtx, cfg, kind, id, sel.Model, liveChecks)
		}()
	}
	wg.Wait()

	// Prefer an alternate with confirmed usage over one whose meter could not
	// be read.
	for _, st := range results {
		if st.allowed && st.confirmed {
			return st.account, nil
		}
	}
	for _, st := range results {
		if st.allowed {
			return st.account, nil
		}
	}

	denied := append([]subAgentAccountStatus{primary}, results...)
	return "", formatSubAgentUsageDenial(cfg, kind, sel, denied)
}

func (c *coordinator) checkOneSubAgentAccount(ctx context.Context, cfg *config.Config, kind catwalk.Type, account, model string, liveChecks bool) subAgentAccountStatus {
	acct := fallback.Account{Kind: kind, ID: account}
	status := subAgentAccountStatus{account: account}
	if liveChecks {
		switch {
		case kind != config.TypeAGYCLI && config.HasAccounts(kind) && !accounts.SignedIn(kind, account):
			status.reason = "not signed in"
			return status
		case (kind == config.TypeOpenCodeCLI || kind == config.TypeOpenCodeZenCLI || kind == config.TypeCommandCodeCLI) && !cliagent.SignedIn(kind):
			status.reason = "not signed in"
			return status
		}

		readCtx, cancel := context.WithTimeout(ctx, subAgentSingleReadBudget)
		err := cliagent.ReadAccountLimitsNow(readCtx, kind, account)
		cancel()

		if errors.Is(err, cliagent.ErrAGYSignedOut) {
			status.reason = "not signed in"
			return status
		}
		if errors.Is(err, cliagent.ErrAGYNoLimits) {
			now := c.fallback.clock()
			r := c.fallbackReadings(now, nil)(acct, model, 0)
			if c.fallbackUseCredits() && (!r.Known || r.Used < 100) {
				status.allowed = true
				status.confirmed = true
				return status
			}
			status.reason = "no usage left"
			return status
		}
		if errors.Is(err, cliagent.ErrNoUsageSource) {
			now := c.fallback.clock()
			r := c.fallbackReadings(now, nil)(acct, model, 0)
			if r.Known && r.Used >= 100 {
				status.reason = formatExhaustedReason(r.OpenAt, now)
				return status
			}
			status.allowed = true
			status.confirmed = true
			return status
		}
		if err == nil {
			status.confirmed = true
		}
	}

	now := c.fallback.clock()
	r := c.fallbackReadings(now, nil)(acct, model, 0)
	if r.Known && r.Used >= 100 {
		if rule, ok := cfg.AccountStopRule(kind, account); ok {
			limits := cliagent.AccountLimits(kind, account, model)
			if blocked, reason, _ := evaluateAccountStopRule(rule, limits, now); blocked {
				status.reason = "stopped because " + reason
				return status
			}
		}
		status.reason = formatExhaustedReason(r.OpenAt, now)
		return status
	}
	status.allowed = true
	return status
}

func formatExhaustedReason(openAt, now time.Time) string {
	if openAt.IsZero() {
		return "no usage left"
	}
	localOpen, localNow := openAt.Local(), now.Local()
	if localOpen.Year() == localNow.Year() && localOpen.YearDay() == localNow.YearDay() {
		return fmt.Sprintf("no usage left (resets at %s)", localOpen.Format("3:04 PM"))
	}
	return fmt.Sprintf("no usage left (resets %s)", localOpen.Format("Mon Jan 2 at 3:04 PM"))
}

func formatSubAgentUsageDenial(cfg *config.Config, kind catwalk.Type, sel config.SelectedModel, denied []subAgentAccountStatus) error {
	target := sel.Provider + "/" + sel.Model
	if p, ok := cfg.Providers.Get(sel.Provider); ok {
		target = taskProviderName(p) + "/" + sel.Model
	}
	if len(denied) == 1 {
		label := accounts.Label(cfg, kind, denied[0].account)
		reason := denied[0].reason
		if reason == "" {
			reason = "no usage left"
		}
		return fmt.Errorf("cannot run sub-agent on %s: %s (%s); pick another model or provider", target, label, reason)
	}
	parts := make([]string, 0, len(denied))
	for _, st := range denied {
		label := accounts.Label(cfg, kind, st.account)
		reason := st.reason
		if reason == "" {
			reason = "no usage left"
		}
		parts = append(parts, fmt.Sprintf("%s: %s", label, reason))
	}
	return fmt.Errorf("cannot run sub-agent on %s: no signed-in account has usage left (%s); pick another model or provider", target, strings.Join(parts, "; "))
}
