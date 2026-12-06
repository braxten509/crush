package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
	"github.com/stretchr/testify/require"
)

// AGY fallback scopes quota marks by model group, drops legacy unscoped marks
// once refilled, reloads newly added accounts from disk, and refuses to switch
// blindly when no other account's live usage confirms room left.
func TestAGYLiveFallbackRefillsNewAccountsAndStrictCheck(t *testing.T) {
	const (
		geminiModel = "gemini-4-neon-xhigh"
		claudeModel = "claude-opus-5-5-high"
		kind        = config.TypeAGYCLI
	)
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: base}

	c, sid := fallbackCoordinator(t, []config.FallbackBlock{useBlock(kind, "agy-2", geminiModel)}, nil, nil)
	c.fallback.now = clock.Now
	c.limitRetries.now = clock.Now
	cfg := c.cfg.Config()
	cfg.Providers.Set(string(kind), config.ProviderConfig{
		ID:   string(kind),
		Name: "AGY",
		Type: kind,
		Models: []catwalk.Model{
			{ID: geminiModel, Name: "Gemini 4 Neon"},
			{ID: claudeModel, Name: "Claude Opus 5.5"},
		},
	})
	cfg.Options.Accounts = []config.Account{
		{ID: "agy-2", Kind: kind},
		{ID: "agy-3", Kind: kind},
	}
	cfg.Options.AccountOrder = map[string][]string{string(kind): {"agy-2", "agy-3", ""}}
	cfg.Options.Fallback = &config.FallbackOrder{On: true, AccountsFirst: true}

	type acctQuota struct {
		geminiUsed  float64
		claudeUsed  float64
		geminiReset time.Time
		err         error
	}
	quotas := map[string]*acctQuota{
		"agy-2": {geminiUsed: 100, claudeUsed: 0, geminiReset: base.Add(2 * time.Hour)},
		"agy-3": {geminiUsed: 0, claudeUsed: 100, geminiReset: base.Add(4 * time.Hour)},
		"":      {geminiUsed: 100, claudeUsed: 100, geminiReset: base.Add(30 * time.Minute)},
	}
	t.Cleanup(cliagent.SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]cliagent.Limit, error){
		kind: func(ctx context.Context) ([]cliagent.Limit, error) {
			id := cliagent.LimitAccount(ctx)
			q, ok := quotas[id]
			if !ok {
				return nil, errors.New("unexpected account " + id)
			}
			if q.err != nil {
				return nil, q.err
			}
			return []cliagent.Limit{
				{Name: "5h", Model: "Gemini 4 Neon", Used: q.geminiUsed, ResetsAt: q.geminiReset},
				{Name: "Weekly", Model: "claude 5.5", Used: q.claudeUsed, ResetsAt: base.Add(48 * time.Hour)},
			}, nil
		},
	}))

	// 1. Running out of Claude on agy-3 must not block Gemini on agy-3.
	c.markOut(fallback.Account{Kind: kind, ID: "agy-3"}, claudeModel, errors.New("agy: Individual quota reached. Resets in 48h."), base)
	// Also simulate a legacy unscoped whole-account mark from an older Crush.
	c.fallback.mu.Lock()
	c.fallback.out[outKey{acct: fallback.Account{Kind: kind, ID: "agy-3"}}] = fallbackOut{until: base.Add(72 * time.Hour), known: true, room: 100}
	c.fallback.mu.Unlock()

	setChatModel(t, c, sid, config.SelectedModel{Provider: string(kind), Model: geminiModel, Account: "agy-2"})
	require.True(t, c.handleAccountError(t.Context(), sid, chatModelOf(t, c, sid), errors.New("agy: Individual quota reached. Resets in 2h.")))
	require.Equal(t, "agy-3", chatModelOf(t, c, sid).Account, "refilled/separate-model AGY account must be picked")

	// 2. Previously exhausted agy-2 refills to 100% left (0% used) and must be
	// picked immediately when agy-3 runs out, even before agy-2's old reset time.
	quotas["agy-2"].geminiUsed = 0
	quotas["agy-3"].geminiUsed = 100
	require.True(t, c.handleAccountError(t.Context(), sid, chatModelOf(t, c, sid), errors.New("agy: Individual quota reached. Resets in 4h.")))
	require.Equal(t, "agy-2", chatModelOf(t, c, sid).Account, "earlier refilled AGY account must be usable again")

	// 3. When every other account is full or fails live reading, fallback must
	// not switch blindly; it stays on the current account and waits for the
	// soonest reset across all accounts ("" resets in 30m).
	quotas["agy-2"].geminiUsed = 100
	quotas["agy-3"].err = errors.New("usage report timed out")
	require.True(t, c.handleAccountError(t.Context(), sid, chatModelOf(t, c, sid), errors.New("agy: Individual quota reached. Resets in 2h.")))
	require.Equal(t, "agy-2", chatModelOf(t, c, sid).Account, "must not switch blindly when no account confirms room")
	waits := readPendingFile(t, c).Waits
	require.Len(t, waits, 1)
	require.Equal(t, "", waits[0].Account, "should wait for the soonest refilling AGY account")

	// 4. Adding a brand-new account (agy-4) to global config on disk is picked
	// up live without restarting the engine.
	quotas["agy-4"] = &acctQuota{geminiUsed: 10, claudeUsed: 0, geminiReset: base.Add(5 * time.Hour)}
	globalPath := c.cfg.GlobalDataPath()
	diskData, err := json.Marshal(map[string]any{
		"providers": map[string]any{
			string(kind): map[string]any{
				"id":   string(kind),
				"name": "AGY",
				"type": string(kind),
				"models": []map[string]any{
					{"id": geminiModel, "name": "Gemini 4 Neon"},
				},
			},
		},
		"options": map[string]any{
			"accounts": []map[string]any{
				{"id": "agy-2", "kind": string(kind)},
				{"id": "agy-3", "kind": string(kind)},
				{"id": "agy-4", "kind": string(kind)},
			},
			"account_order": map[string][]string{string(kind): {"agy-2", "agy-3", ""}},
			"fallback":      map[string]any{"on": true, "accounts_first": true},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(globalPath, diskData, 0o600))
	require.True(t, c.cfg.ChangedOnDisk())

	quotas["agy-3"].err = nil
	quotas["agy-3"].geminiUsed = 100
	require.True(t, c.handleAccountError(t.Context(), sid, chatModelOf(t, c, sid), errors.New("agy: Individual quota reached. Resets in 2h.")))
	require.Equal(t, "agy-4", chatModelOf(t, c, sid).Account, "newly added AGY account on disk must be picked live")
}
