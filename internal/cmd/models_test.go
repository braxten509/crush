package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/oauth"
	"github.com/stretchr/testify/require"
)

func TestPrintModelsJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CRUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".codex"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte("{}"), 0o600))
	require.NoError(t, os.MkdirAll(config.AccountDir("codex-2"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(config.AccountDir("codex-2"), "auth.json"), []byte("{}"), 0o600))

	cfg := &config.Config{
		Options: &config.Options{
			Accounts:        []config.Account{{ID: "codex-2", Kind: config.TypeCodexCLI, Name: "Backup"}},
			OwnAccountNames: map[string]string{string(config.TypeCodexCLI): "Main"},
		},
		Providers: csync.NewMapFrom(map[string]config.ProviderConfig{
			"codex-cli": {ID: "codex-cli", Name: "Codex", Type: config.TypeCodexCLI, Models: []catwalk.Model{
				{ID: "gpt-6.1-sol", Name: "GPT-6.1 Sol", Reasoning: catwalk.Reasoning{
					Thinking:           catwalk.ThinkingToggleable,
					EffortLevels:       catwalk.NewEffortLevels("low", "high"),
					DefaultEffortLevel: "high",
				}},
			}},
			"grok-cli": {ID: "grok-cli", Name: "Grok", Type: config.TypeGrokCLI, Models: []catwalk.Model{{ID: "grok-4.7", Name: "Grok 4.7"}}},
			"off":      {ID: "off", Disable: true, Models: []catwalk.Model{{ID: "hidden"}}},
		}),
	}

	var out bytes.Buffer
	require.NoError(t, printModelsJSON(&out, cfg, ""))
	var list []modelInfo
	require.NoError(t, json.Unmarshal(out.Bytes(), &list))
	require.Equal(t, []modelInfo{
		{
			Provider: "codex-cli", ProviderName: "Codex", Model: "gpt-6.1-sol", Name: "GPT-6.1 Sol",
			ReasoningLevels: []string{"low", "high"}, DefaultReasoningEffort: "high", Fast: true,
			Accounts: []accountInfo{{ID: "default", Label: "Main"}, {ID: "codex-2", Label: "Backup"}},
		},
		{Provider: "grok-cli", ProviderName: "Grok", Model: "grok-4.7", Name: "Grok 4.7", ReasoningLevels: []string{}},
	}, list)

	out.Reset()
	require.NoError(t, printModelsJSON(&out, cfg, "grok"))
	require.NoError(t, json.Unmarshal(out.Bytes(), &list))
	require.Len(t, list, 1)
}

func TestPrintModelsJSONUsesSubscriptionCatalog(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Providers: csync.NewMapFrom(map[string]config.ProviderConfig{
		"xai":    {ID: "xai", OAuthToken: &oauth.Token{}, Models: []catwalk.Model{{ID: "api-only"}}, GrokModels: []catwalk.Model{{ID: "grok-plan", Name: "Grok Plan"}}},
		"openai": {ID: "openai", OAuthToken: &oauth.Token{}, Models: []catwalk.Model{{ID: "api-only"}}, ChatGPTModels: []catwalk.Model{{ID: "chatgpt-plan", Name: "ChatGPT Plan"}}},
	})}
	var out bytes.Buffer
	require.NoError(t, printModelsJSON(&out, cfg, ""))
	var list []modelInfo
	require.NoError(t, json.Unmarshal(out.Bytes(), &list))
	require.Len(t, list, 2)
	require.Equal(t, "chatgpt-plan", list[0].Model)
	require.Equal(t, "grok-plan", list[1].Model)
}
