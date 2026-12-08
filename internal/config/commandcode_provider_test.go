package config

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/env"
	"github.com/stretchr/testify/require"
)

func TestCommandCodeModelListAndProviders(t *testing.T) {
	body := []byte(`{
		"object": "list",
		"data": [
			{
				"id": "claude-sonnet-4-6",
				"owned_by": "command-code",
				"name": "Claude Sonnet 4.6",
				"context_length": 200000,
				"supported_endpoints": ["/messages"]
			},
			{
				"id": "claude-fable-5-2",
				"owned_by": "command-code",
				"name": "Claude Fable 5.2",
				"context_length": 1000000,
				"supported_endpoints": ["/messages"]
			},
			{
				"id": "gpt-6.2-sol",
				"owned_by": "command-code",
				"name": "GPT-6.2 Sol",
				"context_length": 1050000,
				"supported_endpoints": ["/chat/completions", "/responses"]
			},
			{
				"id": "thinkingmachines/inkling-2-small",
				"owned_by": "command-code",
				"name": "Inkling 2 Small",
				"context_length": 1000000,
				"supported_endpoints": ["/chat/completions", "/responses"]
			},
			{
				"id": "jev-decision",
				"owned_by": "commandcode",
				"supported_endpoints": ["/provider/v1/systemone"]
			}
		]
	}`)

	// An aggregator entry without effort levels comes first in the catalog;
	// the native maker entry must still win.
	catalog := []catwalk.Provider{
		{
			ID: "aihubmix",
			Models: []catwalk.Model{{
				ID:            "claude-sonnet-4-6",
				Name:          "Claude Sonnet 4.6",
				ContextWindow: 200000,
			}},
		},
		{
			ID: catwalk.InferenceProviderAnthropic,
			Models: []catwalk.Model{{
				ID:               "claude-sonnet-4-6",
				Name:             "Claude Sonnet 4.6",
				ContextWindow:    200000,
				DefaultMaxTokens: 64000,
				Capabilities:     catwalk.Capabilities{Vision: true},
				Pricing:          catwalk.Pricing{Input: 3, Output: 15},
				Reasoning: catwalk.Reasoning{
					Thinking:           catwalk.ThinkingToggleable,
					EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high", "max"),
					DefaultEffortLevel: "high",
				},
			}},
		},
	}

	models, err := LoadCommandCodeModels(body, catalog)
	require.NoError(t, err)

	byID := map[string]catwalk.Model{}
	for _, m := range models {
		byID[m.ID] = m
	}
	require.ElementsMatch(t, []string{"claude-sonnet-4-6", "claude-fable-5-2", "gpt-6.2-sol", "thinkingmachines/inkling-2-small"}, keysOf(byID))
	require.Equal(t, catwalk.TypeMessages, byID["claude-sonnet-4-6"].Type)
	require.Equal(t, catwalk.TypeMessages, byID["claude-fable-5-2"].Type)
	require.Equal(t, catwalk.TypeResponses, byID["gpt-6.2-sol"].Type)
	require.Equal(t, catwalk.TypeCompletions, byID["thinkingmachines/inkling-2-small"].Type)
	require.True(t, byID["claude-sonnet-4-6"].Capabilities.Vision)
	require.Equal(t, []string{"low", "medium", "high", "max"}, byID["claude-sonnet-4-6"].ReasoningEffortLevels())
	require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, byID["claude-fable-5-2"].ReasoningEffortLevels())
	require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, byID["gpt-6.2-sol"].ReasoningEffortLevels())
	require.Equal(t, []string{"low", "medium", "high"}, byID["thinkingmachines/inkling-2-small"].ReasoningEffortLevels())
	require.Equal(t, 3.0, byID["claude-sonnet-4-6"].Pricing.Input)

	var seenAuths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		_, _ = w.Write(body)
	}))
	t.Setenv("CRUSH_CACHE_DIR", t.TempDir())
	listCommandCode, commandCodeModelsURL = true, server.URL+"/provider/v1/models"
	t.Cleanup(func() { listCommandCode, commandCodeModelsURL = false, commandCodeDefaultModelsURL })

	load := func() *Config {
		cfg := &Config{Providers: csync.NewMapFrom(map[string]ProviderConfig{
			CommandCodeProviderID:        {APIKey: "cmd-key-1"},
			CommandCodeProviderID + "-2": {Name: "Command Code (2)", APIKey: "cmd-key-2"},
		})}
		cfg.setDefaults("/tmp", "")
		cfg.Options.DisableDefaultProviders = true
		testEnv := env.NewFromMap(map[string]string{"PATH": os.Getenv("PATH")})
		_, err := cfg.configureProviders(context.Background(), testEnv, NewShellVariableResolver(testEnv), catalog)
		require.NoError(t, err)
		return cfg
	}

	cfg := load()
	require.ElementsMatch(t, []string{"Bearer cmd-key-1", "Bearer cmd-key-2"}, seenAuths)
	for _, id := range []string{CommandCodeProviderID, CommandCodeProviderID + "-2"} {
		p, ok := cfg.Providers.Get(id)
		require.True(t, ok, id)
		require.True(t, IsCommandCodeProvider(p), id)
		require.Equal(t, commandCodeBaseURL, p.BaseURL)
		require.Len(t, p.Models, 4)
	}

	// With Command Code unreachable, the cached model list still loads.
	server.Close()
	cfg = load()
	p, ok := cfg.Providers.Get(CommandCodeProviderID)
	require.True(t, ok)
	require.Len(t, p.Models, 4)
}
