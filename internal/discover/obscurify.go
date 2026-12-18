package discover

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"charm.land/catwalk/v3/pkg/catwalk"
)

type obscurifyModel struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	ContextLength       int64  `json:"context_length"`
	MaxCompletionTokens int64  `json:"max_completion_tokens"`
	Architecture        struct {
		Input []string `json:"input_modalities"`
	} `json:"architecture"`
	Pricing struct {
		Prompt     json.Number `json:"prompt"`
		Completion json.Number `json:"completion"`
		CacheRead  json.Number `json:"input_cache_read"`
		CacheWrite json.Number `json:"input_cache_write"`
	} `json:"pricing"`
	SupportedParameters []string             `json:"supported_parameters"`
	Reasoning           *openRouterReasoning `json:"reasoning"`
	SupportedEfforts    []string             `json:"supported_efforts"`
	DefaultEffort       string               `json:"default_effort"`
}

// obscurifyThinkingSiblings returns the set of lowercased base model IDs that
// have an explicit ":thinking" sibling in list (such as
// "orca/orcacyber-flash-1.0" beside "orca/orcacyber-flash-1.0:thinking"). The
// bare model is the non-thinking variant and must not borrow effort levels.
func obscurifyThinkingSiblings(list []obscurifyModel) map[string]bool {
	siblings := make(map[string]bool)
	for _, entry := range list {
		id := strings.ToLower(strings.TrimSpace(entry.ID))
		if base, ok := strings.CutSuffix(id, ":thinking"); ok && base != "" {
			siblings[base] = true
		}
	}
	return siblings
}

func obscurifyReasoningMeta(entry obscurifyModel, thinkingSiblings map[string]bool) (explicit []string, defaultEffort string, supportsReasoning, allowLookup bool) {
	if entry.Reasoning != nil {
		explicit = entry.Reasoning.SupportedEfforts
		defaultEffort = entry.Reasoning.DefaultEffort
	}
	if len(explicit) == 0 && len(entry.SupportedEfforts) > 0 {
		explicit = entry.SupportedEfforts
	}
	if defaultEffort == "" {
		defaultEffort = entry.DefaultEffort
	}
	id := strings.ToLower(strings.TrimSpace(entry.ID))
	thinkingTag := strings.HasSuffix(id, ":thinking")
	supportsReasoning = len(explicit) > 0 ||
		entry.Reasoning != nil ||
		thinkingTag ||
		slices.Contains(entry.SupportedParameters, "reasoning") ||
		slices.Contains(entry.SupportedParameters, "reasoning_effort")
	if !supportsReasoning && thinkingSiblings[id] {
		return nil, "", false, false
	}
	// Obscurify often omits supported_parameters entirely, so allow live
	// catalog matching unless parameters were explicitly listed without any
	// reasoning support or a ":thinking" sibling proves this ID is non-thinking.
	allowLookup = supportsReasoning || len(entry.SupportedParameters) == 0
	return explicit, defaultEffort, supportsReasoning, allowLookup
}

// readObscurifyLiveEfforts reads Obscurify's public /models list and indexes
// each model's provider-reported effort metadata by lowercased model ID.
func readObscurifyLiveEfforts(ctx context.Context, baseURL string) (map[string]LiveEffort, error) {
	base := strings.TrimRight(baseURL, "/")
	var list struct {
		Data []obscurifyModel `json:"data"`
	}
	if err := getJSON(ctx, base+"/models", &list); err != nil {
		return nil, err
	}
	siblings := obscurifyThinkingSiblings(list.Data)
	efforts := make(map[string]LiveEffort, len(list.Data))
	for _, entry := range list.Data {
		id := strings.ToLower(strings.TrimSpace(entry.ID))
		if id == "" {
			continue
		}
		explicit, def, supports, allowLookup := obscurifyReasoningMeta(entry, siblings)
		levels, normDef := NormalizeEffortLevels(explicit, def)
		efforts[id] = LiveEffort{
			Levels:       levels,
			Default:      cmp.Or(normDef, strings.ToLower(strings.TrimSpace(def))),
			Thinking:     supports,
			ExplicitNone: !allowLookup,
		}
	}
	return efforts, nil
}

// ObscurifyCatalog reads the public catalog without sending the account key.
// Keep every model ID, including unavailable models and those without tools.
func ObscurifyCatalog(ctx context.Context, baseURL string, headers map[string]string, resolver Resolver) ([]catwalk.Model, error) {
	resp, err := doRequest(ctx, http.MethodGet, baseURL, "/models", "", headers, resolver, nil)
	if err != nil {
		return nil, fmt.Errorf("reading the Obscurify catalog: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("reading the Obscurify catalog: %s", resp.Status)
	}
	var list struct {
		Data []obscurifyModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("reading the Obscurify catalog: %w", err)
	}
	siblings := obscurifyThinkingSiblings(list.Data)
	effortIdx := cachedOrFetchOpenRouterEfforts(ctx)
	models := make([]catwalk.Model, 0, len(list.Data))
	for _, entry := range list.Data {
		if entry.ID == "" {
			continue
		}
		size := cmp.Or(entry.ContextLength, int64(200000))
		price := entry.Pricing
		name := cmp.Or(entry.Name, entry.ID)
		explicit, def, supports, allowLookup := obscurifyReasoningMeta(entry, siblings)
		models = append(models, catwalk.Model{
			ID:               entry.ID,
			Name:             name,
			ContextWindow:    size,
			DefaultMaxTokens: min(openRouterMaxTokens, cmp.Or(entry.MaxCompletionTokens, size/2)),
			Capabilities:     catwalk.Capabilities{Vision: slices.Contains(entry.Architecture.Input, "image")},
			Pricing:          catwalk.Pricing{Input: perMillion(price.Prompt.String()), Output: perMillion(price.Completion.String()), CacheHit: perMillion(price.CacheRead.String()), CacheCreate: perMillion(price.CacheWrite.String())},
			Reasoning:        resolveDynamicReasoning(explicit, def, !allowLookup, supports, allowLookup, entry.ID, name, effortIdx),
		})
	}
	return models, nil
}
