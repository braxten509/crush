package providers

import (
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
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		lastZDR = r.Header.Get("x-cmd-zdr")
		lastXKey = r.Header.Get("X-Api-Key")
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	zdrOn := true
	models := []catwalk.Model{
		{ID: "claude-sonnet-4-6", Type: catwalk.TypeMessages},
		{ID: "gpt-5.5", Type: catwalk.TypeResponses},
		{ID: "deepseek/deepseek-v4.1-flash", Type: catwalk.TypeCompletions},
	}

	cases := []struct {
		name     string
		modelID  string
		zdr      *bool
		wantPath string
		wantZDR  string
	}{
		{name: "claude messages without zdr", modelID: "claude-sonnet-4-6", wantPath: "/provider/v1/messages", wantZDR: "0"},
		{name: "claude messages with zdr", modelID: "claude-sonnet-4-6", zdr: &zdrOn, wantPath: "/provider/v1/messages", wantZDR: "1"},
		{name: "openai responses with zdr", modelID: "gpt-5.5", zdr: &zdrOn, wantPath: "/provider/v1/responses", wantZDR: "1"},
		{name: "compat completions without zdr", modelID: "deepseek/deepseek-v4.1-flash", wantPath: "/provider/v1/chat/completions", wantZDR: "0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			lastPath, lastAuth, lastZDR, lastXKey = "", "", "", ""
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
			selected := config.SelectedModel{Provider: provider.ID, Model: tc.modelID}
			builder := Builder{Config: config.NewTestStore(&config.Config{Options: &config.Options{}})}
			built, err := builder.Provider(provider, selected, false)
			require.NoError(t, err)
			lm, err := built.LanguageModel(t.Context(), tc.modelID)
			require.NoError(t, err)
			_, _ = lm.Generate(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.wantPath, lastPath)
			require.Equal(t, "Bearer cmd-secret", lastAuth)
			require.Equal(t, tc.wantZDR, lastZDR)
			require.Empty(t, lastXKey)
			require.Equal(t, "should-not-leak", os.Getenv("ANTHROPIC_API_KEY"))
		})
	}
}
