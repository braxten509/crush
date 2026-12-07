package cliagent

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestLimitParsing(t *testing.T) {
	t.Parallel()

	claude := claudeRateLimit([]byte(`{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.16,"resetsAt":1790421000},"seven_day":{"utilization":0.81,"resetsAt":1790470800}}}}`))
	require.Len(t, claude, 2)
	require.Equal(t, "5h", claude[0].Name)
	require.InDelta(t, 16, claude[0].Used, 0.001)
	require.Equal(t, "Weekly", claude[1].Name)
	require.Equal(t, time.Unix(1790470800, 0), claude[1].ResetsAt)

	// Resets in the future, or Left() reports the window as full again.
	resets := time.Now().Add(time.Hour).Unix()
	var snap codexSnapshot
	require.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"limitId":"codex","primary":{"usedPercent":73,"windowDurationMins":10080,"resetsAt":%d},"secondary":{"usedPercent":5,"windowDurationMins":300,"resetsAt":0}}`, resets), &snap))
	codex := snap.limits()
	require.Equal(t, []Limit{{Name: "Weekly", Used: 73, ResetsAt: time.Unix(resets, 0)}, {Name: "5h", Used: 5}}, codex)
	require.InDelta(t, 27, codex[0].Left(), 0.001)

	other := "codex_other"
	snap.LimitID = &other
	require.Nil(t, snap.limits(), "other quota buckets are ignored")

	past := Limit{Used: 90, ResetsAt: time.Now().Add(-time.Minute)}
	require.InDelta(t, 100, past.Left(), 0.001, "a window that reset is full again")
}

func TestGrokBilling(t *testing.T) {
	t.Parallel()

	limits, err := grokBilling([]byte(`{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2026-10-01T23:03:33.462849+00:00"},"creditUsagePercent":{"val":42}}}`))
	require.NoError(t, err)
	require.Len(t, limits, 1)
	require.Equal(t, "Weekly", limits[0].Name)
	require.InDelta(t, 42, limits[0].Used, 0.001)

	limits, err = grokBilling([]byte(`{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2026-10-01T23:03:33Z"}}}`))
	require.NoError(t, err)
	require.InDelta(t, 100, limits[0].Left(), 0.001, "nothing used yet")
}

func TestClaudeRateLimitSingleWindow(t *testing.T) {
	t.Parallel()

	single := claudeRateLimit([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","rateLimitType":"five_hour","utilization":0.65,"resetsAt":1790421000}}`))
	require.Equal(t, []Limit{{Name: "5h", Used: 65, ResetsAt: time.Unix(1790421000, 0)}}, single)

	zero := claudeRateLimit([]byte(`{"type":"rate_limit_event","rate_limit_info":{"rateLimitType":"seven_day","utilization":0,"resetsAt":1790470800}}`))
	require.Equal(t, []Limit{{Name: "Weekly", Used: 0, ResetsAt: time.Unix(1790470800, 0)}}, zero)

	missing := claudeRateLimit([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","rateLimitType":"five_hour","resetsAt":1790421000}}`))
	require.Nil(t, missing)

	both := claudeRateLimit([]byte(`{"type":"rate_limit_event","rate_limit_info":{"rateLimitType":"five_hour","utilization":0.99,"resetsAt":1790421000,"unifiedWindows":{"five_hour":{"utilization":0.42,"resetsAt":1790421000}}}}`))
	require.Len(t, both, 1)
	require.InDelta(t, 42, both[0].Used, 0.001)

	partial := claudeRateLimit([]byte(`{"type":"rate_limit_event","rate_limit_info":{"rateLimitType":"five_hour","utilization":0.66,"resetsAt":1790421000,"unifiedWindows":{"seven_day":{"utilization":0.51,"resetsAt":1790470800}}}}`))
	require.Len(t, partial, 2)
	require.Equal(t, "Weekly", partial[0].Name)
	require.Equal(t, "5h", partial[1].Name)
	require.InDelta(t, 66, partial[1].Used, 0.001)
}

func TestMergeTurnLimitsPreservesOtherWindows(t *testing.T) {
	key := limitKey{config.TypeClaudeCode, "merge-turn-test"}
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	t.Cleanup(func() { ForgetAccountLimits(key.kind, key.account) })

	setLimits(key, []Limit{
		{Name: "5h", Used: 12, ResetsAt: reset},
		{Name: "Weekly", Used: 39, ResetsAt: reset},
		{Name: "Weekly Fable", Used: 43, ResetsAt: reset, Model: "Fable"},
	}, -1)

	require.Nil(t, mergeTurnLimits(key, nil))

	setLimits(key, mergeTurnLimits(key, []Limit{{Name: "5h", Used: 68, ResetsAt: reset}}), -1)
	require.Equal(t, []Limit{
		{Name: "5h", Used: 68, ResetsAt: reset},
		{Name: "Weekly", Used: 39, ResetsAt: reset},
		{Name: "Weekly Fable", Used: 43, ResetsAt: reset, Model: "Fable"},
	}, AccountLimits(key.kind, key.account, "fable"))

	setLimits(key, mergeTurnLimits(key, []Limit{{Name: "Weekly", Used: 88, ResetsAt: reset}}), -1)
	require.Equal(t, []Limit{
		{Name: "5h", Used: 68, ResetsAt: reset},
		{Name: "Weekly", Used: 88, ResetsAt: reset},
		{Name: "Weekly Fable", Used: 43, ResetsAt: reset, Model: "Fable"},
	}, AccountLimits(key.kind, key.account, "fable"))
}

func TestSubscribeLimits(t *testing.T) {
	key := limitKey{config.TypeClaudeCode, "sub-test"}
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	t.Cleanup(func() {
		SetLimitsHook(nil)
		ForgetAccountLimits(key.kind, key.account)
	})

	var hookCalls, sub1Calls, sub2Calls atomic.Int32
	SetLimitsHook(func(kind catwalk.Type, account string) {
		if kind == key.kind && account == key.account {
			hookCalls.Add(1)
		}
	})
	unsub1 := SubscribeLimits(func(kind catwalk.Type, account string) {
		if kind != key.kind || account != key.account {
			return
		}
		// Reading the store inside a subscriber callback must not deadlock.
		_ = AccountLimits(kind, account, "")
		sub1Calls.Add(1)
	})
	defer unsub1()
	unsub2 := SubscribeLimits(func(kind catwalk.Type, account string) {
		if kind == key.kind && account == key.account {
			sub2Calls.Add(1)
		}
	})
	defer unsub2()

	setLimits(key, []Limit{{Name: "5h", Used: 50, ResetsAt: reset}}, -1)
	require.Equal(t, int32(1), hookCalls.Load())
	require.Equal(t, int32(1), sub1Calls.Load())
	require.Equal(t, int32(1), sub2Calls.Load())

	unsub1()
	unsub1() // Idempotent.
	setLimits(key, []Limit{{Name: "5h", Used: 70, ResetsAt: reset}}, -1)
	require.Equal(t, int32(2), hookCalls.Load())
	require.Equal(t, int32(1), sub1Calls.Load())
	require.Equal(t, int32(2), sub2Calls.Load())
}
