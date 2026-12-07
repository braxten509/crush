package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/accounts"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
)

// ErrAccountBlocked is returned when an account's configured usage stop rule
// refuses a turn and no fallback account is available.
var ErrAccountBlocked = errors.New("account blocked by stop rule")

type stopRuleSpan struct {
	name  string
	label string
	floor float64
}

func stopRuleSpans(rule config.AccountStopRule) []stopRuleSpan {
	var spans []stopRuleSpan
	if rule.FiveHour > 0 {
		spans = append(spans, stopRuleSpan{name: "5h", label: "5-hour", floor: rule.FiveHour})
	}
	if rule.Weekly > 0 {
		spans = append(spans, stopRuleSpan{name: "Weekly", label: "Weekly", floor: rule.Weekly})
	}
	if rule.Monthly > 0 {
		spans = append(spans, stopRuleSpan{name: "Monthly", label: "Monthly", floor: rule.Monthly})
	}
	return spans
}

func matchesSpanName(limitName, spanName string) bool {
	return limitName == spanName || strings.HasPrefix(limitName, spanName+" ")
}

func limitLeftAt(l cliagent.Limit, now time.Time) float64 {
	if !l.ResetsAt.IsZero() && !l.ResetsAt.After(now) {
		return 100
	}
	return max(0, 100-l.Used)
}

func spanLowestLeft(limits []cliagent.Limit, spanName string, now time.Time) (left float64, resetsAt time.Time, found bool) {
	var matched, whole []cliagent.Limit
	for _, l := range limits {
		if !matchesSpanName(l.Name, spanName) {
			continue
		}
		matched = append(matched, l)
		if l.Model == "" {
			whole = append(whole, l)
		}
	}
	pick := matched
	if len(whole) > 0 {
		pick = whole
	}
	if len(pick) == 0 {
		return 0, time.Time{}, false
	}
	left = 100
	found = true
	for i, l := range pick {
		rem := limitLeftAt(l, now)
		if i == 0 || rem < left {
			left = rem
			resetsAt = l.ResetsAt
		} else if rem == left && l.ResetsAt.After(resetsAt) {
			resetsAt = l.ResetsAt
		}
	}
	return left, resetsAt, true
}

// evaluateAccountStopRule checks whether limits trigger rule at now.
// Under "any", any configured window at or below its floor blocks and openAt
// is the latest reset among triggered windows. Under "all", every configured
// window must be present and at or below its floor, and openAt is the earliest
// reset among them.
func evaluateAccountStopRule(rule config.AccountStopRule, limits []cliagent.Limit, now time.Time) (blocked bool, reason string, openAt time.Time) {
	spans := stopRuleSpans(rule)
	if len(spans) == 0 || len(limits) == 0 {
		return false, "", time.Time{}
	}
	mode := rule.NormalizedMode()
	var triggered []string
	unknownReset := false
	for _, s := range spans {
		left, reset, ok := spanLowestLeft(limits, s.name, now)
		if !ok {
			if mode == config.AccountStopAll {
				return false, "", time.Time{}
			}
			continue
		}
		if left > s.floor {
			if mode == config.AccountStopAll {
				return false, "", time.Time{}
			}
			continue
		}
		triggered = append(triggered, fmt.Sprintf("%s is at %d%% left (stop at %d%%)", s.label, int(math.Round(left)), int(math.Round(s.floor))))
		if reset.IsZero() {
			unknownReset = true
			continue
		}
		if mode == config.AccountStopAll {
			if openAt.IsZero() || reset.Before(openAt) {
				openAt = reset
			}
		} else if reset.After(openAt) {
			openAt = reset
		}
	}
	if len(triggered) == 0 {
		return false, "", time.Time{}
	}
	if mode == config.AccountStopAll && len(triggered) < len(spans) {
		return false, "", time.Time{}
	}
	if unknownReset {
		openAt = time.Time{}
	}
	return true, strings.Join(triggered, " and "), openAt
}

// checkAccountStopRule checks a selected account against its configured stop
// rule. When allowRefresh is true and no cached limits exist, it refreshes
// once before deciding; if still unreadable, it allows the run with a warning.
func (c *coordinator) checkAccountStopRule(ctx context.Context, kind catwalk.Type, account, model string, allowRefresh bool) (blocked bool, err error, warning string) {
	if kind == "" || c.cfg == nil {
		return false, nil, ""
	}
	cfg := c.cfg.Config()
	rule, ok := cfg.AccountStopRule(kind, account)
	if !ok {
		return false, nil, ""
	}
	limits := cliagent.AccountLimits(kind, account, model)
	if len(limits) == 0 && allowRefresh {
		_, _ = cliagent.RefreshAccountLimits(ctx, kind, account, false)
		limits = cliagent.AccountLimits(kind, account, model)
	}
	label := accounts.Label(cfg, kind, account)
	if len(limits) == 0 {
		return false, nil, fmt.Sprintf("Could not read usage limits for %s; continuing anyway.", label)
	}
	isBlocked, reason, _ := evaluateAccountStopRule(rule, limits, c.fallback.clock())
	if !isBlocked {
		return false, nil, ""
	}
	return true, fmt.Errorf("%w: %s stopped because %s", ErrAccountBlocked, label, reason), ""
}

// watchAccountStopRule derives a context canceled with ErrAccountBlocked as
// soon as cached or live usage readings for model's account hit its
// configured stop rule. It re-reads live config on every update and checks
// cached limits once on attach so readings written just before stream start
// are not missed.
func watchAccountStopRule(ctx context.Context, cfgStore *config.ConfigStore, model config.SelectedModel, nowFn func() time.Time) (context.Context, func(), func() error) {
	noop := func() {}
	noErr := func() error { return nil }
	if cfgStore == nil || model.Provider == "" {
		return ctx, noop, noErr
	}
	cfg := cfgStore.Config()
	if cfg == nil {
		return ctx, noop, noErr
	}
	kind := fallbackKind(cfg, model.Provider)
	if kind == "" {
		return ctx, noop, noErr
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	watchCtx, cancelCause := context.WithCancelCause(ctx)
	check := func() {
		if watchCtx.Err() != nil {
			return
		}
		curCfg := cfgStore.Config()
		if curCfg == nil {
			return
		}
		rule, ok := curCfg.AccountStopRule(kind, model.Account)
		if !ok {
			return
		}
		limits := cliagent.AccountLimits(kind, model.Account, model.Model)
		if len(limits) == 0 {
			return
		}
		blocked, reason, _ := evaluateAccountStopRule(rule, limits, nowFn())
		if !blocked {
			return
		}
		label := accounts.Label(curCfg, kind, model.Account)
		cancelCause(fmt.Errorf("%w: %s stopped because %s", ErrAccountBlocked, label, reason))
	}
	unsub := cliagent.SubscribeLimits(func(updatedKind catwalk.Type, updatedAccount string) {
		if updatedKind != kind || updatedAccount != model.Account {
			return
		}
		check()
	})
	check()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			unsub()
			cancelCause(nil)
		})
	}
	stopErr := func() error {
		if cause := context.Cause(watchCtx); errors.Is(cause, ErrAccountBlocked) {
			return cause
		}
		return nil
	}
	return watchCtx, stop, stopErr
}
