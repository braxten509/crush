package config

import (
	"os"
	"slices"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/home"
)

// Provider types backed by an installed agent CLI instead of an HTTP API.
// Turns run through the CLI itself (its own tools, login and settings), and
// Crush hands the conversation over when the user switches between them.
const (
	TypeClaudeCode     catwalk.Type = "claude-code"
	TypeCodexCLI       catwalk.Type = "codex-cli"
	TypeGrokCLI        catwalk.Type = "grok-cli"
	TypeAGYCLI         catwalk.Type = "agy-cli"
	TypeOpenCodeCLI    catwalk.Type = "opencode-cli"
	TypeOpenCodeZenCLI catwalk.Type = "opencode-zen-cli"
	// TypeCommandCodeCLI is Command Code's own CLI, run over ACP. Its Go
	// plan pays only inside the CLI: the Provider API refuses Go keys
	// (owner, 2026-12-08).
	TypeCommandCodeCLI catwalk.Type = "commandcode-cli"
)

// IsCLIProviderType reports whether t is driven through an agent CLI.
func IsCLIProviderType(t catwalk.Type) bool {
	return slices.ContainsFunc(cliProviders, func(p cliProvider) bool { return p.cfg.Type == t })
}

var claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// OpenCode Zen's free DeepSeek is the one model with a switch that keeps it
// on its whole context (options.opencode_zen_free_deepseek_full_context).
// Zen caps it at 200000 tokens; the paid model of its family holds a million.
const (
	OpenCodeZenFreeDeepSeekModel  = "opencode/deepseek-v4.1-flash-free"
	OpenCodeZenFreeDeepSeekWindow = 1_000_000
)

type cliProvider struct {
	bin string
	cfg ProviderConfig
	// small is the model used for titles; the last model if it's missing.
	small string
}

// Built-in model lists, used until discovery (cli_models.go) has cached
// what each CLI actually offers. Users can also override them in config.
var cliProviders = []cliProvider{
	{"claude", ProviderConfig{
		ID:       string(TypeClaudeCode),
		Name:     "Claude Code",
		Type:     TypeClaudeCode,
		FlatRate: true,
		Models: []catwalk.Model{
			{ID: "opus", Name: "Claude Opus", ContextWindow: 400_000, DefaultMaxTokens: 32_000, Reasoning: cliReasoning(claudeEfforts, "high"), Capabilities: catwalk.Capabilities{Vision: true}},
			{ID: "fable", Name: "Claude Fable", ContextWindow: 400_000, DefaultMaxTokens: 32_000, Reasoning: cliReasoning(claudeEfforts, "high"), Capabilities: catwalk.Capabilities{Vision: true}},
			{ID: "sonnet", Name: "Claude Sonnet", ContextWindow: 400_000, DefaultMaxTokens: 32_000, Reasoning: cliReasoning(claudeEfforts, "high"), Capabilities: catwalk.Capabilities{Vision: true}},
			{ID: "haiku", Name: "Claude Haiku", ContextWindow: 400_000, DefaultMaxTokens: 32_000, Capabilities: catwalk.Capabilities{Vision: true}},
		},
	}, "haiku"},
	{"codex", ProviderConfig{
		ID:       string(TypeCodexCLI),
		Name:     "Codex",
		Type:     TypeCodexCLI,
		FlatRate: true,
		Models: []catwalk.Model{
			{ID: "gpt-6-astra", Name: "GPT-6 Astra", ContextWindow: 872_000, DefaultMaxTokens: 64_000, Reasoning: cliReasoning([]string{"low", "medium", "high", "xhigh", "max", "ultra"}, "medium"), Capabilities: catwalk.Capabilities{Vision: true}},
			{ID: "gpt-6-sol", Name: "GPT-6 Sol", ContextWindow: 400_000, DefaultMaxTokens: 64_000, Reasoning: cliReasoning([]string{"low", "medium", "high", "xhigh", "max", "ultra"}, "medium"), Capabilities: catwalk.Capabilities{Vision: true}},
			{ID: "gpt-6-luna", Name: "GPT-6 Luna", ContextWindow: 400_000, DefaultMaxTokens: 64_000, Reasoning: cliReasoning([]string{"low", "medium", "high", "xhigh", "max"}, "medium"), Capabilities: catwalk.Capabilities{Vision: true}},
			{ID: "gpt-5.6-terra", Name: "GPT-5.6 Terra", ContextWindow: 400_000, DefaultMaxTokens: 64_000, Reasoning: cliReasoning([]string{"low", "medium", "high", "xhigh", "max", "ultra"}, "medium"), Capabilities: catwalk.Capabilities{Vision: true}},
		},
	}, "gpt-6-luna"},
	{"grok", ProviderConfig{
		ID:       string(TypeGrokCLI),
		Name:     "Grok",
		Type:     TypeGrokCLI,
		FlatRate: true,
		Models:   cliModels("grok-4.7", "Grok 4.7", "grok-4.7-build-fast", "Grok 4.7 Build Fast", "grok-4.6", "Grok 4.6", "grok-4.5", "Grok 4.5"),
	}, "grok-4.7-build-fast"},
	{"agy", ProviderConfig{
		ID:       string(TypeAGYCLI),
		Name:     "Antigravity",
		Type:     TypeAGYCLI,
		FlatRate: true,
		Models:   cliModels("gemini-3.1-pro-high", "Gemini 3.1 Pro (High)", "gemini-3.8-flash-high", "Gemini 3.8 Flash (High)", "claude-opus-4-6-thinking", "Claude Opus 4.6 (Thinking)", "gemini-3.8-flash-low", "Gemini 3.8 Flash (Low)"),
	}, "gemini-3.8-flash-low"},
	{"opencode", ProviderConfig{
		ID:       string(TypeOpenCodeCLI),
		Name:     "OpenCode Go",
		Type:     TypeOpenCodeCLI,
		FlatRate: true,
		Models: cliModels(
			"opencode-go/beam-free", "beam-free",
			"opencode-go/claude-haiku-5-5", "claude-haiku-5-5",
			"opencode-go/deepseek-v4-pro", "deepseek-v4-pro",
			"opencode-go/deepseek-v4.1-flash", "deepseek-v4.1-flash",
			"opencode-go/gemini-4-argon-contributor", "gemini-4-argon-contributor",
			"opencode-go/glm-5.2", "glm-5.2",
			"opencode-go/glm-5.3", "glm-5.3",
			"opencode-go/glm-5.3-flash", "glm-5.3-flash",
			"opencode-go/gpt-5.6-luna", "gpt-5.6-luna",
			"opencode-go/gpt-6-luna", "gpt-6-luna",
			"opencode-go/grok-4.7", "grok-4.7",
			"opencode-go/hy3", "hy3",
			"opencode-go/hy4-preview", "hy4-preview",
			"opencode-go/kimi-k2.7-code", "kimi-k2.7-code",
			"opencode-go/kimi-k3", "kimi-k3",
			"opencode-go/longcat-2.0", "longcat-2.0",
			"opencode-go/longcat-2.5-preview-free", "longcat-2.5-preview-free",
			"opencode-go/mimo-v2.5", "mimo-v2.5",
			"opencode-go/mimo-v2.5-pro", "mimo-v2.5-pro",
			"opencode-go/mimo-v2.6-flash", "mimo-v2.6-flash",
			"opencode-go/mimo-v2.6-pro", "mimo-v2.6-pro",
			"opencode-go/minimax-m3", "minimax-m3",
			"opencode-go/minimax-m3.1-flash-free", "minimax-m3.1-flash-free",
			"opencode-go/muse-spark-1.2-contributor", "muse-spark-1.2-contributor",
			"opencode-go/muse-spark-1.3-contributor", "muse-spark-1.3-contributor",
			"opencode-go/qwen3.7-plus", "qwen3.7-plus",
			"opencode-go/qwen3.8-flash", "qwen3.8-flash",
			"opencode-go/qwen3.8-max", "qwen3.8-max",
			"opencode-go/step-5-preview", "step-5-preview",
		),
	}, "opencode-go/glm-5.3-flash"},
	{"opencode", ProviderConfig{
		ID:       string(TypeOpenCodeZenCLI),
		Name:     "OpenCode Zen",
		Type:     TypeOpenCodeZenCLI,
		FlatRate: true,
		Models: []catwalk.Model{
			{ID: "opencode/deepseek-v4.1-flash-free", Name: "DeepSeek V4.1 Flash Free", ContextWindow: 200_000, DefaultMaxTokens: 32_000},
			{ID: "opencode/beam-free", Name: "Beam Free", ContextWindow: 1_048_576, DefaultMaxTokens: 131_072},
			{ID: "opencode/big-pickle", Name: "Big Pickle", ContextWindow: 200_000, DefaultMaxTokens: 32_000},
			{ID: "opencode/flint-40b-free", Name: "Flint 40B Free", ContextWindow: 262_144, DefaultMaxTokens: 65_536},
			{ID: "opencode/glm-5.3-flash-free", Name: "GLM-5.3-Flash Free", ContextWindow: 200_000, DefaultMaxTokens: 32_000},
			{ID: "opencode/mimo-v2.6-flash-free", Name: "MiMo-V2.6-Flash Free", ContextWindow: 200_000, DefaultMaxTokens: 32_000},
			{ID: "opencode/nemotron-3-ultra-free", Name: "Nemotron 3 Ultra Free", ContextWindow: 1_000_000, DefaultMaxTokens: 128_000},
			{ID: "opencode/nemotron-3.5-lightning-free", Name: "Nemotron 3.5 Lightning Free", ContextWindow: 262_144, DefaultMaxTokens: 262_144},
			{ID: "opencode/nemotron-3.5-super-vl-free", Name: "Nemotron 3.5 Super VL Free", ContextWindow: 1_048_576, DefaultMaxTokens: 131_072},
		},
	}, "opencode/deepseek-v4.1-flash-free"},
	{"commandcode", ProviderConfig{
		ID:       string(TypeCommandCodeCLI),
		Name:     "Command Code",
		Type:     TypeCommandCodeCLI,
		FlatRate: true,
		Models: cliModels(
			"deepseek/deepseek-v4.1-flash", "DeepSeek V4.1 Flash",
			"z-ai/glm-5.3-flash", "GLM-5.3 Flash",
			"zai-org/GLM-5.3", "GLM-5.3",
			"moonshotai/Kimi-K3", "Kimi K3",
			"MiniMaxAI/MiniMax-M3", "MiniMax M3",
			"Qwen/Qwen3.8-Max", "Qwen 3.8 Max",
		),
	}, "deepseek/deepseek-v4.1-flash"},
}

// cliModels builds models from id, name pairs. These CLIs don't report
// context sizes, so all get the same generous defaults.
func cliModels(idNames ...string) []catwalk.Model {
	var models []catwalk.Model
	for i := 0; i+1 < len(idNames); i += 2 {
		models = append(models, catwalk.Model{ID: idNames[i], Name: idNames[i+1], ContextWindow: 400_000, DefaultMaxTokens: 32_000})
	}
	return models
}

// Off in tests, so the CLIs installed on the machine running them neither
// leak into provider expectations nor get run.
var (
	detectCLIs    = !testing.Testing()
	refreshModels = !testing.Testing()
)

// Tests must not read the developer's own global config either (this
// fork's setup turns the API providers off there, which many upstream tests
// rely on). Tests that care set these themselves. The folders go in the
// test's scratch home, so no global path leaves it.
func init() {
	if !testing.Testing() {
		return
	}
	for _, key := range []string{"CRUSH_GLOBAL_CONFIG", "CRUSH_GLOBAL_DATA"} {
		if os.Getenv(key) != "" {
			continue
		}
		if dir, err := os.MkdirTemp(home.Dir(), "crush-test-global"); err == nil {
			os.Setenv(key, dir)
		}
	}
}

// addCLIProviders registers the agent CLIs found on path (a PATH list). A
// provider the user configured keeps their settings; missing fields fall
// back to the defaults, so `{"claude-code": {"disable": true}}` is all it
// takes to hide one.
func (c *Config) addCLIProviders(path string) {
	// Before the lists are read: a stale cache is refreshed here so the
	// providers below carry the models and effort levels their CLI just
	// reported (owner, 2026-10-22).
	if detectCLIs && refreshModels {
		maybeRefreshCLIModels(path)
	}
	for _, p := range cliProviders {
		cfg, exists := c.Providers.Get(p.cfg.ID)
		if !exists {
			if !detectCLIs || !onPath(path, p.bin) {
				continue
			}
			cfg = p.cfg
			cfg.Models = c.keepFreeDeepSeekContext(cfg, p.models())
			c.Providers.Set(p.cfg.ID, cfg)
			continue
		}
		cfg.Type = p.cfg.Type
		if cfg.Name == "" {
			cfg.Name = p.cfg.Name
		}
		if len(cfg.Models) == 0 {
			cfg.Models = p.models()
		}
		cfg.FlatRate = true
		cfg.Models = c.keepFreeDeepSeekContext(cfg, cfg.Models)
		c.Providers.Set(p.cfg.ID, cfg)
	}
}

// keepFreeDeepSeekContext gives OpenCode Zen's free DeepSeek its whole
// window while the switch is on, whatever size the CLI reports. Every other
// model, and the switch being off, gets models unchanged. The list is copied
// so turning the switch back off restores the reported size.
func (c *Config) keepFreeDeepSeekContext(cfg ProviderConfig, models []catwalk.Model) []catwalk.Model {
	if cfg.Type != TypeOpenCodeZenCLI || c.Options == nil || !c.Options.OpenCodeZenFreeDeepSeekFullContext {
		return models
	}
	models = slices.Clone(models)
	for i := range models {
		if models[i].ID == OpenCodeZenFreeDeepSeekModel {
			models[i].ContextWindow = OpenCodeZenFreeDeepSeekWindow
		}
	}
	return models
}

// defaultCLIModels picks the first enabled agent CLI's first model as the
// large model and its small model as the small one.
func (c *Config) defaultCLIModels() (SelectedModel, SelectedModel, bool) {
	for _, p := range cliProviders {
		cfg, ok := c.Providers.Get(p.cfg.ID)
		if !ok || cfg.Disable || len(cfg.Models) == 0 {
			continue
		}
		large := cfg.Models[0]
		small, _ := c.CLISmallModel(cfg.ID)
		return SelectedModel{Provider: cfg.ID, Model: large.ID, MaxTokens: large.DefaultMaxTokens, ReasoningEffort: large.Reasoning.DefaultEffortLevel},
			small, true
	}
	return SelectedModel{}, SelectedModel{}, false
}

// CLISmallModel returns the cheap, fast model an agent CLI uses for titles,
// or false if providerID isn't an agent CLI.
func (c *Config) CLISmallModel(providerID string) (SelectedModel, bool) {
	cfg, ok := c.Providers.Get(providerID)
	i := slices.IndexFunc(cliProviders, func(p cliProvider) bool { return p.cfg.ID == providerID })
	if !ok || i < 0 || len(cfg.Models) == 0 {
		return SelectedModel{}, false
	}
	m := cfg.Models[len(cfg.Models)-1]
	if j := slices.IndexFunc(cfg.Models, func(m catwalk.Model) bool { return m.ID == cliProviders[i].small }); j >= 0 {
		m = cfg.Models[j]
	}
	return SelectedModel{Provider: providerID, Model: m.ID, MaxTokens: m.DefaultMaxTokens, ReasoningEffort: m.Reasoning.DefaultEffortLevel}, true
}

func (p cliProvider) models() []catwalk.Model {
	models := cachedModels(p.cfg.ID)
	if len(models) == 0 {
		models = slices.Clone(p.cfg.Models)
	}
	if p.cfg.Type != TypeCodexCLI {
		// Crush hands every other CLI its images. Codex's catalog says per model.
		for i := range models {
			models[i].Capabilities.Vision = true
		}
	}
	return models
}

func onPath(path, bin string) bool {
	return findCLI(path, bin) != ""
}
