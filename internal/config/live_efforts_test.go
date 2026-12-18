package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/discover"
	"github.com/charmbracelet/crush/internal/env"
	"github.com/stretchr/testify/require"
)

// TestLiveEffortsRefreshSavedModels verifies that already-saved models across
// online providers update their effort levels from live_efforts.json while
// leaving native-managed providers (Tinfoil, Anthropic, Gemini 2) and explicit
// non-thinking models untouched.
func TestLiveEffortsRefreshSavedModels(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	discoveryDir := filepath.Join(dir, "discovered_models")
	snapshot := discover.LiveEffortCatalog{
		Updated:           time.Now(),
		OpenRouterUpdated: time.Now(),
		OpenRouter: []discover.LiveEffortEntry{
			{ID: "deepseek/deepseek-v4.1-flash-1017", Name: "DeepSeek: DeepSeek V4.1 Flash 1017", Levels: []string{"low", "high", "max"}, Default: "high"},
			{ID: "openai/gpt-6.1-sol", Name: "OpenAI: GPT-6.1 Sol", Levels: []string{"low", "medium", "high", "xhigh", "max"}, Default: "high"},
			{ID: "google/gemini-4-neon", Name: "Google: Gemini 4 Neon", Levels: []string{"minimal", "low", "medium", "high", "max"}, Default: "high"},
			{ID: "google/gemini-2.5-flash", Name: "Google: Gemini 2.5 Flash", Levels: []string{"low", "high"}, Default: "high"},
			{ID: "google/gemma-4-31b-it", Name: "Google: Gemma 4 31B", Levels: []string{"minimal", "low", "medium", "high", "xhigh", "max"}, Default: "minimal", Wildcard: true},
			{ID: "anthropic/claude-haiku-4.5", Name: "Anthropic: Claude Haiku 4.5", Levels: []string{"minimal", "low", "medium", "high", "xhigh", "max"}, Default: "minimal", Wildcard: true},
		},
		Provider: map[string]map[string]discover.LiveEffort{
			discover.LiveEffortVendorOrcaRouter: {
				"orca/orcacyber-flash-1.0": {Thinking: true},
				"orca/orcacyber-ultra-1.0": {Thinking: true},
				"plain/coder":              {ExplicitNone: true},
			},
			discover.LiveEffortVendorTrustedRouter: {
				"vendor/no-effort": {ExplicitNone: true},
			},
		},
	}
	data, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "live_efforts.json"), data, 0o600))

	fixedLMH := catwalk.Reasoning{
		Thinking:           catwalk.ThinkingToggleable,
		EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high"),
		DefaultEffortLevel: "medium",
	}
	cfg := &Config{
		Providers: csync.NewMapFrom(map[string]ProviderConfig{
			OrcaRouterProviderID: {
				ID: OrcaRouterProviderID, BaseURL: orcaRouterBaseURL, Type: catwalk.TypeCompletions,
				Models: []catwalk.Model{
					{ID: "orca/orcacyber-flash-1.0", Name: "DeepSeek V4.1 Flash Abliterated", Reasoning: fixedLMH},
					{ID: "orca/orcacyber-ultra-1.0", Name: "OrcaCyber Ultra 1.0", Reasoning: fixedLMH},
					{ID: "plain/coder", Name: "Plain Coder", Reasoning: fixedLMH},
				},
			},
			"openrouter": {
				ID: "openrouter", BaseURL: "https://openrouter.ai/api/v1", Type: catwalk.TypeCompletions,
				Models: []catwalk.Model{
					{ID: "deepseek/deepseek-v4.1-flash-1017", Name: "DeepSeek V4.1 Flash 1017", Reasoning: fixedLMH},
					{ID: "anthropic/claude-haiku-4.5", Name: "Claude Haiku 4.5", Reasoning: fixedLMH},
				},
			},
			"deepinfra": {
				ID: "deepinfra", BaseURL: "https://api.deepinfra.com/v1/openai", Type: catwalk.TypeCompletions,
				Models: []catwalk.Model{
					{ID: "deepseek-ai/DeepSeek-V4.1-Flash-1017", Name: "DeepSeek V4.1 Flash 1017"},
					{ID: "deepseek-ai/DeepSeek-V4.1-Flash-1017-chat", Name: "DeepSeek V4.1 Flash 1017", Reasoning: catwalk.Reasoning{Thinking: catwalk.ThinkingNever}},
				},
			},
			"trustedrouter": {
				ID: "trustedrouter", BaseURL: TrustedRouterURL, Type: catwalk.TypeCompletions,
				Models: []catwalk.Model{
					{ID: "dealignai/deepseek-v4.1-flash-1017-uncensored", Name: "DeepSeek V4.1 Flash 1017 Uncensored"},
					{ID: "vendor/no-effort", Name: "No Effort", Reasoning: fixedLMH},
				},
			},
			CodexAPIProviderID: {
				ID: CodexAPIProviderID, BaseURL: "https://api.openai.com/v1", Type: catwalk.TypeResponses,
				Models: []catwalk.Model{
					{ID: "gpt-6.1-sol-ultrafast", Name: "GPT-6.1 Sol Ultrafast", Reasoning: fixedLMH},
				},
			},
			"gemini": {
				ID: "gemini", BaseURL: "https://generativelanguage.googleapis.com", Type: catwalk.TypeCompletions,
				Models: []catwalk.Model{
					{ID: "gemini-4-neon", Name: "Gemini 4 Neon", Reasoning: fixedLMH},
					{ID: "gemini-2.5-flash", Name: "Gemini 2.5 Flash", Reasoning: catwalk.Reasoning{Thinking: catwalk.ThinkingToggleable}},
					{ID: "gemma-4-31b-it", Name: "Gemma 4 31B IT", Reasoning: fixedLMH},
				},
			},
			"anthropic": {
				ID: "anthropic", BaseURL: "https://api.anthropic.com", Type: catwalk.TypeMessages,
				Models: []catwalk.Model{
					{ID: "claude-haiku-4-5-20251001", Name: "Claude Haiku 4.5", Reasoning: catwalk.Reasoning{Thinking: catwalk.ThinkingToggleable}},
				},
			},
			"tinfoil-2": {
				ID: "tinfoil-2", BaseURL: tinfoilBaseURL, Type: catwalk.TypeCompletions,
				Models: []catwalk.Model{
					{ID: "deepseek-v4-1-flash", Name: "DeepSeek V4.1 Flash", Reasoning: fixedLMH},
				},
			},
		}),
	}

	s := &providerSetup{
		cfg:          cfg,
		resolver:     NewShellVariableResolver(env.NewFromMap(nil)),
		discoveryDir: discoveryDir,
	}
	s.applyLiveEfforts()

	orca, _ := cfg.Providers.Get(OrcaRouterProviderID)
	require.Equal(t, []string{"low", "high", "max"}, orca.Models[0].ReasoningEffortLevels())
	require.Equal(t, "high", orca.Models[0].Reasoning.DefaultEffortLevel)
	require.Equal(t, []string{"low", "medium", "high", "max"}, orca.Models[1].ReasoningEffortLevels())
	require.Empty(t, orca.Models[2].ReasoningEffortLevels(), "ExplicitNone clears stale OrcaRouter efforts")

	or, _ := cfg.Providers.Get("openrouter")
	require.Equal(t, []string{"low", "high", "max"}, or.Models[0].ReasoningEffortLevels())
	require.Equal(t, []string{"minimal", "low", "medium", "high", "xhigh", "max"}, or.Models[1].ReasoningEffortLevels(), "OpenRouter exact match still applies OpenRouter wildcards")

	di, _ := cfg.Providers.Get("deepinfra")
	require.Equal(t, []string{"low", "high", "max"}, di.Models[0].ReasoningEffortLevels())
	require.Empty(t, di.Models[1].ReasoningEffortLevels(), "explicit ThinkingNever stays without effort levels")

	tr, _ := cfg.Providers.Get("trustedrouter")
	require.Equal(t, []string{"low", "high", "max"}, tr.Models[0].ReasoningEffortLevels())
	require.Empty(t, tr.Models[1].ReasoningEffortLevels(), "explicit empty TrustedRouter entry clears stale efforts")

	codex, _ := cfg.Providers.Get(CodexAPIProviderID)
	require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, codex.Models[0].ReasoningEffortLevels())
	require.Equal(t, "high", codex.Models[0].Reasoning.DefaultEffortLevel)

	gem, _ := cfg.Providers.Get("gemini")
	require.Equal(t, []string{"minimal", "low", "medium", "high", "xhigh"}, gem.Models[0].ReasoningEffortLevels(), "Google keeps valid thinking_level values plus Gemini 4 xhigh without max")
	require.Empty(t, gem.Models[1].ReasoningEffortLevels(), "Gemini 2 uses thinking_budget and keeps no effort levels")
	require.Equal(t, []string{"low", "medium", "high"}, gem.Models[2].ReasoningEffortLevels(), "OpenRouter wildcard does not overwrite Gemma 4 on Gemini")

	anth, _ := cfg.Providers.Get("anthropic")
	require.Empty(t, anth.Models[0].ReasoningEffortLevels(), "Anthropic direct API keeps its own effort list without OpenRouter overrides")

	tf, _ := cfg.Providers.Get("tinfoil-2")
	require.Equal(t, []string{"low", "medium", "high"}, tf.Models[0].ReasoningEffortLevels(), "Tinfoil keeps its own effort_map levels")
}
