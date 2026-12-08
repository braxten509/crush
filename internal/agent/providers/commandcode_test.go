package providers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestCommandCodeRoutesEndpointsAndZDRHeader(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "should-not-leak")

	var (
		mu       sync.Mutex
		lastPath string
		lastAuth string
		lastZDR  string
		lastXKey string
		lastBody []byte
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		lastZDR = r.Header.Get("x-cmd-zdr")
		lastXKey = r.Header.Get("X-Api-Key")
		lastBody = body
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	zdrOn := true
	models := []catwalk.Model{
		{
			ID:   "claude-sonnet-4-6",
			Type: catwalk.TypeMessages,
			Reasoning: catwalk.Reasoning{
				Thinking:           catwalk.ThinkingToggleable,
				EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high", "max"),
				DefaultEffortLevel: "high",
			},
		},
		{
			ID:   "gpt-6.2-sol",
			Type: catwalk.TypeResponses,
			Reasoning: catwalk.Reasoning{
				Thinking:           catwalk.ThinkingToggleable,
				EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high", "xhigh", "max"),
				DefaultEffortLevel: "medium",
			},
		},
		{
			ID:   "thinkingmachines/inkling-2-small",
			Type: catwalk.TypeCompletions,
			Reasoning: catwalk.Reasoning{
				Thinking:           catwalk.ThinkingToggleable,
				EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high"),
				DefaultEffortLevel: "medium",
			},
		},
	}

	cases := []struct {
		name     string
		modelID  string
		effort   string
		zdr      *bool
		wantPath string
		wantZDR  string
		checkReq func(t *testing.T, body map[string]any)
	}{
		{
			name: "claude messages without zdr", modelID: "claude-sonnet-4-6", effort: "max",
			wantPath: "/provider/v1/messages", wantZDR: "0",
			checkReq: func(t *testing.T, body map[string]any) {
				cfg, _ := body["output_config"].(map[string]any)
				require.Equal(t, "max", cfg["effort"])
			},
		},
		{
			name: "claude messages with zdr", modelID: "claude-sonnet-4-6", effort: "high", zdr: &zdrOn,
			wantPath: "/provider/v1/messages", wantZDR: "1",
		},
		{
			name: "openai responses with zdr and gpt-6 effort", modelID: "gpt-6.2-sol", effort: "xhigh", zdr: &zdrOn,
			wantPath: "/provider/v1/responses", wantZDR: "1",
			checkReq: func(t *testing.T, body map[string]any) {
				reasoning, _ := body["reasoning"].(map[string]any)
				require.Equal(t, "xhigh", reasoning["effort"])
			},
		},
		{
			name: "compat completions without zdr and effort", modelID: "thinkingmachines/inkling-2-small", effort: "high",
			wantPath: "/provider/v1/chat/completions", wantZDR: "0",
			checkReq: func(t *testing.T, body map[string]any) {
				require.Equal(t, "high", body["reasoning_effort"])
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			lastPath, lastAuth, lastZDR, lastXKey, lastBody = "", "", "", "", nil
			mu.Unlock()

			provider := config.ProviderConfig{
				ID:                config.CommandCodeProviderID,
				Type:              catwalk.TypeCompletions,
				BaseURL:           server.URL + "/provider/v1",
				APIKey:            "cmd-secret",
				ExtraHeaders:      map[string]string{"X-Cmd-Zdr": "0"},
				ZeroDataRetention: tc.zdr,
				Models:            models,
			}
			var catwalkModel catwalk.Model
			for _, m := range models {
				if m.ID == tc.modelID {
					catwalkModel = m
				}
			}
			selected := config.SelectedModel{Provider: provider.ID, Model: tc.modelID, ReasoningEffort: tc.effort}
			builder := Builder{Config: config.NewTestStore(&config.Config{Options: &config.Options{}})}
			built, err := builder.Provider(provider, selected, false)
			require.NoError(t, err)
			lm, err := built.LanguageModel(t.Context(), tc.modelID)
			require.NoError(t, err)
			_, _ = lm.Generate(t.Context(), fantasy.Call{
				Prompt:          fantasy.Prompt{fantasy.NewUserMessage("hi")},
				ProviderOptions: Options(catwalkModel, selected, provider),
			})

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.wantPath, lastPath)
			require.Equal(t, "Bearer cmd-secret", lastAuth)
			require.Equal(t, tc.wantZDR, lastZDR)
			require.Empty(t, lastXKey)
			require.Equal(t, "should-not-leak", os.Getenv("ANTHROPIC_API_KEY"))
			if tc.checkReq != nil {
				var parsed map[string]any
				require.NoError(t, json.Unmarshal(lastBody, &parsed))
				tc.checkReq(t, parsed)
			}
		})
	}
}
