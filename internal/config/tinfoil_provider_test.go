package config

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/env"
	"github.com/stretchr/testify/require"
)

// Tinfoil's own model list decides what Crush offers: only chat models that
// can use tools, with their prices, sizes and thinking settings.
func TestTinfoilModelList(t *testing.T) {
	body, err := os.ReadFile("testdata/tinfoil-models.json")
	require.NoError(t, err)
	models, err := LoadTinfoilModels(body)
	require.NoError(t, err)
	byID := map[string]catwalk.Model{}
	for _, m := range models {
		byID[m.ID] = m
	}
	require.ElementsMatch(t, []string{"deepseek-v4-1-flash", "glm-5-3", "kimi-k3", "llama3-3-70b", "gemma4-31b", "gpt-oss-120b"}, keysOf(byID))

	ds := byID["deepseek-v4-1-flash"]
	require.Equal(t, "DeepSeek V4.1 Flash", ds.Name)
	require.Equal(t, int64(1048576), ds.ContextWindow)
	require.Equal(t, 0.65, ds.Pricing.Input)
	require.Equal(t, 1.45, ds.Pricing.Output)
	require.Equal(t, 0.13, ds.Pricing.CacheHit)
	require.True(t, ds.CanReason())
	require.True(t, ds.Capabilities.Vision)
	require.Equal(t, []string{"low", "medium", "high"}, ds.ReasoningEffortLevels())
	require.Positive(t, ds.DefaultMaxTokens)

	require.True(t, byID["gemma4-31b"].CanReason())
	require.Empty(t, byID["gemma4-31b"].ReasoningEffortLevels())
	require.False(t, byID["llama3-3-70b"].CanReason())

	r, ok := TinfoilThinking("deepseek-v4-1-flash")
	require.True(t, ok)
	require.Equal(t, "xhigh", r.EffortMap["high"])
	require.Equal(t, map[string]any{"chat_template_kwargs": map[string]any{"thinking": false}}, r.Disable)
}

// A model with only a partial intelligence map still exposes every effort level
// advertised in reasoning_params.effort_map (like Inkling 2 Small on Tinfoil).
func TestTinfoilEffortLevelsIncludeEffortMap(t *testing.T) {
	body := []byte(`{
		"data": [{
			"id": "inkling-2-small",
			"name": "Inkling 2 Small",
			"type": "chat",
			"context_window": 262144,
			"endpoints": ["/v1/chat/completions"],
			"reasoning": true,
			"tool_calling": true,
			"intelligence": {"medium": 31},
			"reasoning_params": {
				"effort_map": {"low": "low", "medium": "high", "high": "max"},
				"params": {
					"/v1/chat/completions": {
						"enable": {"chat_template_kwargs": {"reasoning_effort": "$EFFORT"}}
					}
				}
			}
		}]
	}`)
	models, err := LoadTinfoilModels(body)
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, []string{"low", "medium", "high"}, models[0].ReasoningEffortLevels())
	require.Equal(t, "medium", models[0].Reasoning.DefaultEffortLevel)
}

// Every Tinfoil account gets the live list; with Tinfoil out of reach the
// last list read is used.
func TestTinfoilProvidersLoad(t *testing.T) {
	body, err := os.ReadFile("testdata/tinfoil-models.json")
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Setenv("CRUSH_CACHE_DIR", t.TempDir())
	listTinfoil, tinfoilModelsURL = true, server.URL+"/v1/models"
	t.Cleanup(func() { listTinfoil, tinfoilModelsURL = false, tinfoilDefaultModelsURL })

	load := func() *Config {
		cfg := &Config{Providers: csync.NewMapFrom(map[string]ProviderConfig{
			TinfoilProviderID: {APIKey: "key-1"},
			// An account added in Settings: a copy saved with an old list.
			TinfoilProviderID + "-2": {
				Name: "Tinfoil (2)", Type: catwalk.TypeCompletions, BaseURL: tinfoilBaseURL, APIKey: "key-2",
				Models: []catwalk.Model{{ID: "old-model"}},
			},
		})}
		cfg.setDefaults("/tmp", "")
		cfg.Options.DisableDefaultProviders = true
		testEnv := env.NewFromMap(map[string]string{"PATH": os.Getenv("PATH")})
		_, err := cfg.configureProviders(context.Background(), testEnv, NewShellVariableResolver(testEnv), nil)
		require.NoError(t, err)
		return cfg
	}
	check := func(cfg *Config) {
		for _, id := range []string{TinfoilProviderID, TinfoilProviderID + "-2"} {
			p, ok := cfg.Providers.Get(id)
			require.True(t, ok, id)
			require.True(t, IsTinfoilProvider(p), id)
			require.Len(t, p.Models, 6, id)
			require.Equal(t, tinfoilBaseURL, p.BaseURL)
		}
		p, _ := cfg.Providers.Get(TinfoilProviderID)
		require.Equal(t, "key-1", p.APIKey)
	}
	check(load())
	server.Close()
	check(load())
}

// A cached Tinfoil list returns right away instead of blocking startup on a
// slow network endpoint.
func TestTinfoilCachedLoadDoesNotBlockOnSlowServer(t *testing.T) {
	body, err := os.ReadFile("testdata/tinfoil-models.json")
	require.NoError(t, err)
	block := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	t.Cleanup(func() {
		close(block)
		server.Close()
	})
	cacheDir := t.TempDir()
	t.Setenv("CRUSH_CACHE_DIR", cacheDir)
	cacheFile := tinfoilCachePath()
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, body, 0o644))
	stale := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(cacheFile, stale, stale))

	tinfoilModelsURL = server.URL + "/v1/models"
	t.Cleanup(func() { tinfoilModelsURL = tinfoilDefaultModelsURL })

	start := time.Now()
	models := tinfoilModels(context.Background())
	require.Len(t, models, 6)
	require.Less(t, time.Since(start), 500*time.Millisecond)
}

func keysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
