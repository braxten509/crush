package config

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
)

// CommandCodeProviderID is Command Code's Provider API, which serves
// Anthropic, OpenAI and open-weight models through one key. Like Tinfoil it
// is always listed, key or not, so Settings → Accounts can add the key, and
// its models come from Command Code's live /models list.
const CommandCodeProviderID = "commandcode"

const (
	commandCodeBaseURL          = "https://api.commandcode.ai/provider/v1"
	commandCodeDefaultModelsURL = commandCodeBaseURL + "/models"
)

var (
	// listCommandCode is off in tests, so their provider lists hold only what
	// they set up.
	listCommandCode      = !testing.Testing()
	commandCodeModelsURL = commandCodeDefaultModelsURL
)

// IsCommandCodeProvider reports whether pc is a Command Code account: the
// Command Code entry, another account copied from it ("commandcode-2"), or
// any entry that talks to commandcode.ai.
func IsCommandCodeProvider(pc ProviderConfig) bool {
	if isNumberedProviderID(pc.ID, CommandCodeProviderID) {
		return true
	}
	u, err := url.Parse(pc.BaseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "commandcode.ai" || strings.HasSuffix(host, ".commandcode.ai")
}

// isNumberedProviderID reports whether id is base or base followed by one or
// more "-<number>" suffixes (e.g. "commandcode-2", "commandcode-2-2").
func isNumberedProviderID(id, base string) bool {
	if id == base {
		return true
	}
	rest, ok := strings.CutPrefix(id, base+"-")
	if !ok || rest == "" {
		return false
	}
	for part := range strings.SplitSeq(rest, "-") {
		if _, err := strconv.Atoi(part); err != nil {
			return false
		}
	}
	return true
}

// commandCodeModel is one entry of Command Code's /provider/v1/models list.
type commandCodeModel struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	DisplayName         string   `json:"display_name"`
	OwnedBy             string   `json:"owned_by"`
	ContextLength       int64    `json:"context_length"`
	ContextWindow       int64    `json:"context_window"`
	MaxCompletionTokens int64    `json:"max_completion_tokens"`
	MaxOutputTokens     int64    `json:"max_output_tokens"`
	SupportedEndpoints  []string `json:"supported_endpoints"`
	Endpoints           []string `json:"endpoints"`
	InputModalities     []string `json:"input_modalities"`
	Multimodal          bool     `json:"multimodal"`
	Reasoning           bool     `json:"reasoning"`
}

// LoadCommandCodeModels reads Command Code's /provider/v1/models body into
// Crush models, setting each model's API endpoint format from its listed
// endpoints and filling in missing context, vision, reasoning and price
// details from catalog.
func LoadCommandCodeModels(body []byte, catalog []catwalk.Provider) ([]catwalk.Model, error) {
	var list struct {
		Data []commandCodeModel `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("reading Command Code's model list: %w", err)
	}
	if len(catalog) == 0 {
		catalog = ModelCatalog()
	}
	var models []catwalk.Model
	seen := make(map[string]bool, len(list.Data))
	for _, entry := range list.Data {
		if entry.ID == "" || seen[entry.ID] {
			continue
		}
		wireType, ok := commandCodeWireType(entry)
		if !ok {
			continue
		}
		seen[entry.ID] = true

		known, hasKnown := findKnownModel(entry.ID, catalog)
		ctxWindow := cmp.Or(entry.ContextLength, entry.ContextWindow)
		if ctxWindow <= 0 && hasKnown {
			ctxWindow = known.ContextWindow
		}
		if ctxWindow <= 0 {
			ctxWindow = 200_000
		}
		maxTokens := cmp.Or(entry.MaxCompletionTokens, entry.MaxOutputTokens)
		if maxTokens <= 0 && hasKnown {
			maxTokens = known.DefaultMaxTokens
		}
		if maxTokens <= 0 {
			maxTokens = min(32_768, ctxWindow/4)
		}
		name := cmp.Or(entry.Name, entry.DisplayName)
		if (name == "" || name == entry.ID) && hasKnown && known.Name != "" {
			name = known.Name
		}
		if name == "" {
			name = entry.ID
		}

		m := catwalk.Model{
			ID:               entry.ID,
			Name:             name,
			Type:             wireType,
			ContextWindow:    ctxWindow,
			DefaultMaxTokens: maxTokens,
		}
		m.Capabilities.Vision = entry.Multimodal ||
			slices.Contains(entry.InputModalities, "image") ||
			(hasKnown && known.Capabilities.Vision)
		if hasKnown {
			m.Pricing = known.Pricing
			if known.CanReason() {
				m.Reasoning = catwalk.Reasoning{
					Thinking:           known.Reasoning.Thinking,
					EffortLevels:       slices.Clone(known.Reasoning.EffortLevels),
					DefaultEffortLevel: known.Reasoning.DefaultEffortLevel,
				}
			}
		} else {
			m.Reasoning = commandCodeFallbackReasoning(entry.ID, wireType)
		}
		if entry.Reasoning && (!m.CanReason() || len(m.Reasoning.EffortLevels) == 0) {
			m.Reasoning = commandCodeFallbackReasoning(entry.ID, wireType)
		}
		models = append(models, m)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("Command Code's model list has no chat models")
	}
	return models, nil
}

// commandCodeWireType picks the API endpoint format for one Command Code
// model based on its supported_endpoints list. Non-chat models (such as
// /systemone or embeddings) return ok=false so they are skipped.
func commandCodeWireType(entry commandCodeModel) (catwalk.Type, bool) {
	endpoints := entry.SupportedEndpoints
	if len(endpoints) == 0 {
		endpoints = entry.Endpoints
	}

	var hasMessages, hasResponses, hasCompletions bool
	for _, ep := range endpoints {
		clean := strings.TrimRight(strings.ToLower(strings.TrimSpace(ep)), "/")
		switch {
		case clean == "messages" || strings.HasSuffix(clean, "/messages"):
			hasMessages = true
		case clean == "responses" || strings.HasSuffix(clean, "/responses"):
			hasResponses = true
		case clean == "chat/completions" || strings.HasSuffix(clean, "/chat/completions"):
			hasCompletions = true
		}
	}

	owner := strings.ToLower(strings.TrimSpace(entry.OwnedBy))
	id := strings.ToLower(entry.ID)
	isAnthropic := owner == "anthropic" || strings.HasPrefix(id, "claude") || strings.HasPrefix(id, "anthropic/")
	isOpenAI := owner == "openai" || strings.HasPrefix(id, "openai/") || strings.HasPrefix(id, "gpt-") ||
		strings.HasPrefix(id, "o1") || strings.HasPrefix(id, "o3") || strings.HasPrefix(id, "o4")

	if len(endpoints) > 0 {
		if !hasMessages && !hasResponses && !hasCompletions {
			return "", false
		}
		switch {
		case isAnthropic && hasMessages:
			return catwalk.TypeMessages, true
		case isOpenAI && hasResponses:
			return catwalk.TypeResponses, true
		case hasCompletions:
			return catwalk.TypeCompletions, true
		case hasResponses:
			return catwalk.TypeResponses, true
		default:
			return catwalk.TypeMessages, true
		}
	}

	switch {
	case isAnthropic:
		return catwalk.TypeMessages, true
	case isOpenAI && (strings.Contains(id, "gpt-5") || strings.Contains(id, "gpt-6") || strings.HasPrefix(id, "o3") || strings.HasPrefix(id, "o4")):
		return catwalk.TypeResponses, true
	default:
		return catwalk.TypeCompletions, true
	}
}

// commandCodeNativeProviders are the model makers whose catalog entries
// carry authoritative effort levels and base prices.
var commandCodeNativeProviders = map[string]bool{
	"anthropic":  true,
	"openai":     true,
	"gemini":     true,
	"xai":        true,
	"deepseek":   true,
	"zai":        true,
	"minimax":    true,
	"moonshotai": true,
	"mistral":    true,
}

// commandCodeFallbackReasoning supplies effort levels for brand-new models
// not yet in Crush's built-in catalog, since Command Code's /models list
// omits reasoning metadata.
func commandCodeFallbackReasoning(id string, wireType catwalk.Type) catwalk.Reasoning {
	lower := strings.ToLower(id)
	switch {
	case wireType == catwalk.TypeMessages && strings.HasPrefix(lower, "claude-") && !strings.Contains(lower, "haiku-4-5"):
		return catwalk.Reasoning{
			Thinking:           catwalk.ThinkingToggleable,
			EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high", "xhigh", "max"),
			DefaultEffortLevel: "high",
		}
	case wireType == catwalk.TypeResponses && (strings.HasPrefix(lower, "gpt-6") || strings.HasPrefix(lower, "gpt-5.6")):
		return catwalk.Reasoning{
			Thinking:           catwalk.ThinkingToggleable,
			EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high", "xhigh", "max"),
			DefaultEffortLevel: "medium",
		}
	default:
		return catwalk.Reasoning{
			Thinking:           catwalk.ThinkingToggleable,
			EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high"),
			DefaultEffortLevel: "medium",
		}
	}
}

// findKnownModel looks up a Command Code model ID in the built-in provider
// catalog so models get accurate context windows, vision, reasoning controls
// and base maker prices. Native maker entries and entries with effort levels
// take priority over generic aggregator entries.
func findKnownModel(id string, catalog []catwalk.Provider) (catwalk.Model, bool) {
	bare := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		if i := strings.LastIndex(s, "/"); i >= 0 {
			s = s[i+1:]
		}
		return s
	}
	targetFull := strings.ToLower(strings.TrimSpace(id))
	targetBare := bare(id)

	var best catwalk.Model
	bestScore := -1
	for _, provider := range catalog {
		native := commandCodeNativeProviders[string(provider.ID)]
		for i := range provider.Models {
			m := provider.Models[i]
			exact := strings.ToLower(m.ID) == targetFull
			if !exact && bare(m.ID) != targetBare {
				continue
			}
			score := 0
			if len(m.Reasoning.EffortLevels) > 0 {
				score += 8
			}
			if native {
				score += 4
			}
			if exact {
				score += 2
			}
			if m.Pricing.Input > 0 {
				score++
			}
			if score > bestScore {
				best = m
				bestScore = score
			}
		}
	}
	if bestScore >= 0 {
		return best, true
	}
	return catwalk.Model{}, false
}

// commandCodeCachePath keys the model list cache by endpoint and API key
// fingerprint so switching keys or using separate accounts/endpoints never
// reuses another account's catalog.
func commandCodeCachePath(targetURL, apiKey string) string {
	sum := sha256.Sum256([]byte(targetURL + "\x00" + apiKey))
	return filepath.Join(GlobalCacheDir(), "commandcode-models-"+hex.EncodeToString(sum[:8])+".json")
}

const commandCodeCacheTTL = 15 * time.Minute

var (
	commandCodeRefreshMu  sync.Mutex
	commandCodeRefreshing = map[string]bool{}
)

// commandCodeModels returns the cached Command Code model list for targetURL
// and apiKey immediately when one exists on disk, refreshing it in the
// background once the cache ages past commandCodeCacheTTL. On a first run
// with no cache, it fetches inline.
func commandCodeModels(ctx context.Context, targetURL, apiKey string, catalog []catwalk.Provider) []catwalk.Model {
	path := commandCodeCachePath(targetURL, apiKey)
	if saved, err := os.ReadFile(path); err == nil {
		if models, parseErr := LoadCommandCodeModels(saved, catalog); parseErr == nil && len(models) > 0 {
			if fi, statErr := os.Stat(path); statErr != nil || time.Since(fi.ModTime()) >= commandCodeCacheTTL {
				refreshCommandCodeModelsAsync(path, targetURL, apiKey, catalog)
			}
			return models
		}
	}
	body, err := fetchCommandCodeModelsURL(ctx, targetURL, apiKey)
	if err != nil {
		slog.Warn("Command Code's model list could not be read", "error", err)
		return nil
	}
	models, err := LoadCommandCodeModels(body, catalog)
	if err != nil {
		slog.Warn("Command Code's model list could not be parsed", "error", err)
		return nil
	}
	if mkErr := os.MkdirAll(filepath.Dir(path), 0o755); mkErr == nil {
		_ = os.WriteFile(path, body, 0o644)
	}
	return models
}

func refreshCommandCodeModelsAsync(path, targetURL, apiKey string, catalog []catwalk.Provider) {
	commandCodeRefreshMu.Lock()
	if commandCodeRefreshing[path] {
		commandCodeRefreshMu.Unlock()
		return
	}
	commandCodeRefreshing[path] = true
	commandCodeRefreshMu.Unlock()

	go func() {
		defer func() {
			commandCodeRefreshMu.Lock()
			delete(commandCodeRefreshing, path)
			commandCodeRefreshMu.Unlock()
		}()
		body, err := fetchCommandCodeModelsURL(context.Background(), targetURL, apiKey)
		if err != nil {
			return
		}
		if _, err := LoadCommandCodeModels(body, catalog); err != nil {
			return
		}
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o755); mkErr == nil {
			_ = os.WriteFile(path, body, 0o644)
		}
	}()
}

func fetchCommandCodeModelsURL(ctx context.Context, targetURL, apiKey string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Command Code's model list: %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

func commandCodeModelsEndpoint(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" || trimmed == commandCodeBaseURL {
		return commandCodeModelsURL
	}
	return trimmed + "/models"
}

// addCommandCodeProviders lists the Command Code provider, keeping the saved
// key, name and other settings, and gives each Command Code account its own
// models from its own base URL and key. A disabled entry is left alone.
func (c *Config) addCommandCodeProviders(ctx context.Context, resolver VariableResolver, catalog []catwalk.Provider) {
	if cfg, _ := c.Providers.Get(CommandCodeProviderID); !cfg.Disable {
		cfg.Name = cmp.Or(cfg.Name, "Command Code")
		c.Providers.Set(CommandCodeProviderID, cfg)
	}
	off := false
	for id, pc := range c.Providers.Seq2() {
		pc.ID = id
		if pc.Disable || !IsCommandCodeProvider(pc) {
			continue
		}
		pc.Type = catwalk.TypeCompletions
		pc.BaseURL = cmp.Or(pc.BaseURL, commandCodeBaseURL)
		pc.AutoDiscoverModels = &off

		resolvedBase := pc.BaseURL
		if resolver != nil {
			if v, err := resolver.ResolveValue(pc.BaseURL); err == nil && v != "" {
				resolvedBase = v
			}
		}
		var resolvedKey string
		if pc.APIKey != "" && resolver != nil {
			if v, err := resolver.ResolveValue(pc.APIKey); err == nil && v != "" {
				resolvedKey = v
			}
		}
		targetURL := commandCodeModelsEndpoint(resolvedBase)
		if models := commandCodeModels(ctx, targetURL, resolvedKey, catalog); len(models) > 0 {
			pc.Models = models
			pc.DynamicModels = true
		}
		c.Providers.Set(pc.ID, pc)
	}
}
