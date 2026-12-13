package discover

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"charm.land/catwalk/v3/pkg/catwalk"
)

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
		Data []struct {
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
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("reading the Obscurify catalog: %w", err)
	}
	models := make([]catwalk.Model, 0, len(list.Data))
	for _, entry := range list.Data {
		if entry.ID == "" {
			continue
		}
		size := cmp.Or(entry.ContextLength, int64(200000))
		price := entry.Pricing
		models = append(models, catwalk.Model{
			ID: entry.ID, Name: cmp.Or(entry.Name, entry.ID), ContextWindow: size,
			DefaultMaxTokens: min(openRouterMaxTokens, cmp.Or(entry.MaxCompletionTokens, size/2)),
			Capabilities:     catwalk.Capabilities{Vision: slices.Contains(entry.Architecture.Input, "image")},
			Pricing:          catwalk.Pricing{Input: perMillion(price.Prompt.String()), Output: perMillion(price.Completion.String()), CacheHit: perMillion(price.CacheRead.String()), CacheCreate: perMillion(price.CacheWrite.String())},
		})
	}
	return models, nil
}
