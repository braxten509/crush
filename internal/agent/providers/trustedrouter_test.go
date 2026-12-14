package providers

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

type trustedTransport func(*http.Request) (*http.Response, error)

func (f trustedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTrustedRouterPinnedRequest(t *testing.T) {
	verifiedHosts := []string{"chutes", "confidential-ai", "maple", "privatemode", "tinfoil"}
	cases := []struct {
		name      string
		pin       string
		modelOpts map[string]any
		wantOnly  []string
	}{
		{
			name:     "pinned host",
			pin:      "chutes",
			wantOnly: []string{"chutes"},
		},
		{
			name:      "any verified filters model hosts to verified E2EE set",
			modelOpts: map[string]any{"trustedrouter_hosts": []any{"venice", "chutes", "tinfoil"}},
			wantOnly:  []string{"chutes", "tinfoil"},
		},
		{
			name:     "any verified falls back to verified E2EE list",
			wantOnly: verifiedHosts,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			hits := 0
			http.DefaultTransport = trustedTransport(func(r *http.Request) (*http.Response, error) {
				hits++
				defer r.Body.Close()
				require.Equal(t, "https://api.trustedrouter.com/v1/chat/completions", r.URL.String())
				var data struct {
					Tools    []json.RawMessage `json:"tools"`
					Provider struct {
						Privacy  string   `json:"min_privacy"`
						Only     []string `json:"only"`
						Fallback *bool    `json:"allow_fallbacks"`
					}
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&data))
				require.NotEmpty(t, data.Tools)
				require.Equal(t, "zdr", data.Provider.Privacy)
				require.Equal(t, tc.wantOnly, data.Provider.Only)
				require.NotNil(t, data.Provider.Fallback)
				require.False(t, *data.Provider.Fallback)
				return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://ordinary.invalid/"}}, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
			})
			m := catwalk.Model{ID: "mixed"}
			if tc.modelOpts != nil {
				m.Options.ProviderOptions = tc.modelOpts
			}

			p := config.ProviderConfig{ID: "trustedrouter-2", BaseURL: "https://ordinary.invalid", APIKey: "dummy", Models: []catwalk.Model{m}, ExtraBody: map[string]any{"provider": map[string]string{"min_privacy": "none"}}}
			pins := map[string]string{}
			if tc.pin != "" {
				pins[p.ID+":"+m.ID] = tc.pin
			}
			b := Builder{Config: config.NewTestStore(&config.Config{TrustedRouterPins: pins, Options: &config.Options{}})}
			provider, err := b.Provider(p, config.SelectedModel{Provider: p.ID, Model: m.ID}, false)
			require.NoError(t, err)
			lm, err := provider.LanguageModel(t.Context(), m.ID)
			require.NoError(t, err)
			_, err = lm.Generate(t.Context(), fantasy.Call{
				Prompt: fantasy.Prompt{fantasy.NewUserMessage("hello")},
				Tools:  []fantasy.Tool{fantasy.FunctionTool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}},
			})
			require.Error(t, err)
			require.Positive(t, hits)
		})
	}

	t.Run("rejects unverified explicit pin", func(t *testing.T) {
		m := catwalk.Model{ID: "mixed"}
		p := config.ProviderConfig{ID: "trustedrouter", BaseURL: config.TrustedRouterURL, APIKey: "dummy", Models: []catwalk.Model{m}}
		b := Builder{Config: config.NewTestStore(&config.Config{TrustedRouterPins: map[string]string{p.ID + ":" + m.ID: "venice"}, Options: &config.Options{}})}
		_, err := b.Provider(p, config.SelectedModel{Provider: p.ID, Model: m.ID}, false)
		require.Error(t, err)
	})
}
