package providers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOrcaRouterRequestsAndReceivesInlineCost(t *testing.T) {
	t.Parallel()

	var gotHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-OrcaRouter-Include-Cost")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"orca/orcacyber-zero-1.5","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":200,"total_tokens":1200,"cost_usd":0.42}}`)
	}))
	defer server.Close()

	p := config.ProviderConfig{
		ID:      config.OrcaRouterProviderID,
		Type:    catwalk.TypeCompletions,
		BaseURL: server.URL + "/v1",
		APIKey:  "dummy",
		Models:  []catwalk.Model{{ID: "orca/orcacyber-zero-1.5"}},
	}
	b := Builder{Config: config.NewTestStore(&config.Config{Options: &config.Options{}})}
	provider, err := b.Provider(p, config.SelectedModel{Provider: p.ID, Model: "orca/orcacyber-zero-1.5"}, false)
	require.NoError(t, err)
	lm, err := provider.LanguageModel(t.Context(), "orca/orcacyber-zero-1.5")
	require.NoError(t, err)

	resp, err := lm.Generate(t.Context(), fantasy.Call{
		Prompt: fantasy.Prompt{fantasy.NewUserMessage("hello")},
	})
	require.NoError(t, err)
	require.Equal(t, "true", gotHeader)

	meta, ok := resp.ProviderMetadata[openai.Name].(*openai.ProviderMetadata)
	require.True(t, ok)
	var cost float64
	require.True(t, meta.ExtraField("cost_usd", &cost))
	require.InDelta(t, 0.42, cost, 1e-12)
}
