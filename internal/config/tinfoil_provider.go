package config

import (
	"cmp"
	"context"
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

// TinfoilProviderID is Tinfoil's private inference API, billed per use
// (owner, 2026-10-26). Like the Codex API it is always listed, key or not,
// so Settings → Accounts can add the key. Its models come from Tinfoil's
// own list each time the config loads, and every request goes only to a
// server that proves it is Tinfoil's secure server (providers.tinfoil.go).
const TinfoilProviderID = "tinfoil"

const (
	tinfoilBaseURL          = "https://inference.tinfoil.sh/v1"
	tinfoilDefaultModelsURL = tinfoilBaseURL + "/models"
)

var (
	// listTinfoil is off in tests, so their provider lists hold only what
	// they set up.
	listTinfoil      = !testing.Testing()
	tinfoilModelsURL = tinfoilDefaultModelsURL
)

// TinfoilReasoning is how one Tinfoil model's thinking is switched, as
// Tinfoil's model list gives it: the request body fields that turn it on
// (with "$EFFORT" standing for the effort) and off, and the effort Tinfoil
// sends for each of Crush's levels.
type TinfoilReasoning struct {
	EffortMap map[string]string
	Enable    map[string]any
	Disable   map[string]any
}

var tinfoilReasoning struct {
	sync.RWMutex
	byModel map[string]TinfoilReasoning
}

// TinfoilThinking is how the Tinfoil model id switches its thinking, if it
// has a switch.
func TinfoilThinking(modelID string) (TinfoilReasoning, bool) {
	tinfoilReasoning.RLock()
	defer tinfoilReasoning.RUnlock()
	r, ok := tinfoilReasoning.byModel[modelID]
	return r, ok
}

// IsTinfoilProvider reports whether pc is a Tinfoil account: the Tinfoil
// entry, another account copied from it ("tinfoil-2"), or any entry that
// talks to tinfoil.sh.
func IsTinfoilProvider(pc ProviderConfig) bool {
	if pc.ID == TinfoilProviderID {
		return true
	}
	if n, ok := strings.CutPrefix(pc.ID, TinfoilProviderID+"-"); ok {
		if _, err := strconv.Atoi(n); err == nil {
			return true
		}
	}
	u, err := url.Parse(pc.BaseURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "tinfoil.sh" || strings.HasSuffix(host, ".tinfoil.sh")
}

// tinfoilModel is one entry of Tinfoil's /v1/models.
type tinfoilModel struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	Type          string             `json:"type"`
	ContextWindow int64              `json:"context_window"`
	Endpoints     []string           `json:"endpoints"`
	Multimodal    bool               `json:"multimodal"`
	Reasoning     bool               `json:"reasoning"`
	ToolCalling   bool               `json:"tool_calling"`
	Intelligence  map[string]float64 `json:"intelligence"`
	Pricing       struct {
		In     float64 `json:"inputTokenPricePer1M"`
		Out    float64 `json:"outputTokenPricePer1M"`
		Cached float64 `json:"cachedInputTokenPricePer1M"`
	} `json:"pricing"`
	ReasoningParams *struct {
		EffortMap map[string]string `json:"effort_map"`
		Params    map[string]struct {
			Enable  map[string]any `json:"enable"`
			Disable map[string]any `json:"disable"`
		} `json:"params"`
	} `json:"reasoning_params"`
}

// tinfoilLevels are the effort levels Tinfoil's list may name, in order.
var tinfoilLevels = []string{"low", "medium", "high", "xhigh", "max"}

// LoadTinfoilModels reads Tinfoil's /v1/models body into the models Crush
// can run (chat models that use tools over chat completions) and keeps
// each one's thinking switch for TinfoilThinking.
func LoadTinfoilModels(body []byte) ([]catwalk.Model, error) {
	var list struct {
		Data []tinfoilModel `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("reading Tinfoil's model list: %w", err)
	}
	var models []catwalk.Model
	reasoning := make(map[string]TinfoilReasoning)
	for _, e := range list.Data {
		if e.Type != "chat" || !e.ToolCalling || !slices.Contains(e.Endpoints, "/v1/chat/completions") {
			continue
		}
		m := catwalk.Model{
			ID: e.ID, Name: e.Name,
			ContextWindow: e.ContextWindow, DefaultMaxTokens: min(32768, e.ContextWindow/4),
		}
		m.Pricing = catwalk.Pricing{Input: e.Pricing.In, Output: e.Pricing.Out, CacheHit: e.Pricing.Cached}
		m.Reasoning.Thinking = catwalk.ThinkingNever
		m.Capabilities.Vision = e.Multimodal
		if e.Reasoning {
			m.Reasoning.Thinking = catwalk.ThinkingToggleable
			if p := e.ReasoningParams; p != nil {
				if chat, ok := p.Params["/v1/chat/completions"]; ok {
					reasoning[e.ID] = TinfoilReasoning{EffortMap: p.EffortMap, Enable: chat.Enable, Disable: chat.Disable}
				}
			}
			var levels []string
			for _, level := range tinfoilLevels {
				if _, ok := e.Intelligence[level]; ok {
					levels = append(levels, level)
				}
			}
			// A model can advertise effort settings before it has scores.
			if len(levels) == 0 {
				effortMap := reasoning[e.ID].EffortMap
				for _, level := range tinfoilLevels {
					if effortMap[level] != "" {
						levels = append(levels, level)
					}
				}
			}
			if len(levels) > 0 {
				m.Reasoning.EffortLevels = catwalk.NewEffortLevels(levels...)
			}
			if slices.Contains(levels, "medium") {
				m.Reasoning.DefaultEffortLevel = "medium"
			}
		}
		models = append(models, m)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("Tinfoil's model list has no chat models")
	}
	tinfoilReasoning.Lock()
	tinfoilReasoning.byModel = reasoning
	tinfoilReasoning.Unlock()
	return models, nil
}

func tinfoilCachePath() string {
	return filepath.Join(GlobalCacheDir(), "tinfoil-models.json")
}

const tinfoilCacheTTL = 15 * time.Minute

var tinfoilRefreshMu sync.Mutex
var tinfoilRefreshing bool

// tinfoilModels returns the cached Tinfoil model list immediately when one
// exists on disk, refreshing it in the background once the cache ages past
// tinfoilCacheTTL. On a first run with no cache, it fetches inline.
func tinfoilModels(ctx context.Context) []catwalk.Model {
	path := tinfoilCachePath()
	if saved, err := os.ReadFile(path); err == nil {
		if models, parseErr := LoadTinfoilModels(saved); parseErr == nil && len(models) > 0 {
			if fi, statErr := os.Stat(path); statErr != nil || time.Since(fi.ModTime()) >= tinfoilCacheTTL {
				refreshTinfoilModelsAsync(path)
			}
			return models
		}
	}
	body, err := fetchTinfoilModels(ctx)
	if err != nil {
		slog.Warn("Tinfoil's model list could not be read", "error", err)
		return nil
	}
	models, err := LoadTinfoilModels(body)
	if err != nil {
		slog.Warn("Tinfoil's model list could not be parsed", "error", err)
		return nil
	}
	if mkErr := os.MkdirAll(filepath.Dir(path), 0o755); mkErr == nil {
		_ = os.WriteFile(path, body, 0o644)
	}
	return models
}

func refreshTinfoilModelsAsync(path string) {
	tinfoilRefreshMu.Lock()
	if tinfoilRefreshing {
		tinfoilRefreshMu.Unlock()
		return
	}
	tinfoilRefreshing = true
	url := tinfoilModelsURL
	tinfoilRefreshMu.Unlock()

	go func() {
		defer func() {
			tinfoilRefreshMu.Lock()
			tinfoilRefreshing = false
			tinfoilRefreshMu.Unlock()
		}()
		body, err := fetchTinfoilModelsURL(context.Background(), url)
		if err != nil {
			return
		}
		if _, err := LoadTinfoilModels(body); err != nil {
			return
		}
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o755); mkErr == nil {
			_ = os.WriteFile(path, body, 0o644)
		}
	}()
}

func fetchTinfoilModels(ctx context.Context) ([]byte, error) {
	return fetchTinfoilModelsURL(ctx, tinfoilModelsURL)
}

func fetchTinfoilModelsURL(ctx context.Context, targetURL string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Tinfoil's model list: %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// addTinfoilProviders lists the Tinfoil provider, keeping the saved key,
// name and other settings, and gives every Tinfoil account the current
// models. A disabled entry is left alone.
func (c *Config) addTinfoilProviders(ctx context.Context) {
	if cfg, _ := c.Providers.Get(TinfoilProviderID); !cfg.Disable {
		cfg.Name = cmp.Or(cfg.Name, "Tinfoil")
		c.Providers.Set(TinfoilProviderID, cfg)
	}
	var accounts []ProviderConfig
	for id, pc := range c.Providers.Seq2() {
		pc.ID = id
		if !pc.Disable && IsTinfoilProvider(pc) {
			accounts = append(accounts, pc)
		}
	}
	if len(accounts) == 0 {
		return
	}
	models := tinfoilModels(ctx)
	off := false
	for _, pc := range accounts {
		pc.Type = catwalk.TypeCompletions
		pc.BaseURL = cmp.Or(pc.BaseURL, tinfoilBaseURL)
		pc.AutoDiscoverModels = &off
		if len(models) > 0 {
			pc.Models = models
		}
		c.Providers.Set(pc.ID, pc)
	}
}
