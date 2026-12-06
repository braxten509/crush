package backend

import (
	"testing"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestFallbackSettingsIncludesStopRules(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Options: &config.Options{
			Accounts: []config.Account{
				{ID: "claude-2", Kind: config.TypeClaudeCode, Name: "Second"},
			},
			AccountStopRules: map[string]config.AccountStopRule{
				config.AccountStopRuleKey(config.TypeClaudeCode, ""):         {FiveHour: 20, Mode: config.AccountStopAny},
				config.AccountStopRuleKey(config.TypeClaudeCode, "claude-2"): {FiveHour: 15, Weekly: 10, Mode: config.AccountStopAll},
			},
		},
	}
	got := fallbackSettings(cfg)
	require.Len(t, got.StopRules, 2)
	require.Equal(t, float64(20), got.StopRules["claude-code"].FiveHour)
	require.Equal(t, float64(10), got.StopRules["claude-code/claude-2"].Weekly)

	var foundOwn, foundSecond bool
	for _, a := range got.Accounts {
		if a.Kind == string(config.TypeClaudeCode) && a.ID == "" {
			foundOwn = true
			require.NotNil(t, a.StopRule)
			require.Equal(t, float64(20), a.StopRule.FiveHour)
		}
		if a.Kind == string(config.TypeClaudeCode) && a.ID == "claude-2" {
			foundSecond = true
			require.NotNil(t, a.StopRule)
			require.Equal(t, config.AccountStopAll, a.StopRule.Mode)
		}
	}
	require.True(t, foundOwn)
	require.True(t, foundSecond)
}
