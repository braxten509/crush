package discover

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"charm.land/catwalk/v3/pkg/catwalk"
)

type orcaRouterModel struct {
	openRouterModel
	// MaxCompletionTokens is OrcaRouter's own reply cap, beside the
	// OpenRouter-style top_provider one.
	MaxCompletionTokens int64 `json:"max_completion_tokens"`
	// EndpointTypes and EndpointCapabilities say which APIs serve the
	// model; many chat models list no parameters at all.
	EndpointTypes        []string `json:"supported_endpoint_types"`
	EndpointCapabilities []string `json:"endpoint_capabilities"`
	// SupportedEfforts and DefaultEffort accept flat effort metadata if
	// OrcaRouter exposes it outside the nested reasoning object.
	SupportedEfforts []string `json:"supported_efforts"`
	DefaultEffort    string   `json:"default_effort"`
}

// orcaRouterChat reports whether a model takes chat requests: one that
// lists tools, one whose capabilities name chat_completions, or, with no
// capabilities listed (OrcaRouter's own routers), one served over the
// OpenAI API. Voice models also use the OpenAI API but list audio_speech.
func orcaRouterChat(entry orcaRouterModel) bool {
	if slices.Contains(entry.SupportedParameters, "tools") {
		return true
	}
	if entry.EndpointCapabilities != nil {
		return slices.Contains(entry.EndpointCapabilities, "chat_completions")
	}
	return slices.Contains(entry.EndpointTypes, "openai")
}

// orcaRouterPrice is one entry of OrcaRouter's public /api/pricing list.
// Prices there are ratios: one ratio point is $2 a million input tokens,
// output and cached input are the input price times their own ratio. A
// quota type other than 0 is priced per request, not per token.
type orcaRouterPrice struct {
	ModelName           string               `json:"model_name"`
	DisplayName         string               `json:"display_name"`
	QuotaType           int                  `json:"quota_type"`
	ModelRatio          float64              `json:"model_ratio"`
	CompletionRatio     float64              `json:"completion_ratio"`
	CacheRatio          float64              `json:"cache_ratio"`
	ContextLength       int64                `json:"context_length"`
	MaxCompletionTokens int64                `json:"max_completion_tokens"`
	InputModalities     []string             `json:"input_modalities"`
	SupportedParameters []string             `json:"supported_parameters"`
	Reasoning           *openRouterReasoning `json:"reasoning"`
	SupportedEfforts    []string             `json:"supported_efforts"`
	DefaultEffort       string               `json:"default_effort"`
}

// OrcaRouterCatalog lists OrcaRouter's models from its /models list, which
// is shaped like OpenRouter's. Every chat model is kept, OrcaRouter's own
// auto-pick routers too (owner, 2026-10-28); picture, video, voice and
// search-index models are left out. A model with no size listed gets
// 200K. Models that call tools but only appear on the public price list
// are added after them: /models hides the locked OrcaCyber models, which
// need an approved security account (owner, 2026-10-28). The models come
// back as config entries, ready to be saved under the provider.
func OrcaRouterCatalog(ctx context.Context, baseURL, apiKey string, headers map[string]string, resolver Resolver) ([]catwalk.Model, error) {
	resp, err := doRequest(ctx, http.MethodGet, baseURL, "/models", apiKey, headers, resolver, nil)
	if err != nil {
		return nil, fmt.Errorf("reading the OrcaRouter catalog: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("reading the OrcaRouter catalog: %s: %s", resp.Status, body)
	}
	var list struct {
		Data []orcaRouterModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("reading the OrcaRouter catalog: %w", err)
	}
	effortIdx := cachedOrFetchOpenRouterEfforts(ctx)
	prices := orcaRouterPrices(ctx, baseURL, apiKey, headers, resolver)
	priceByID := make(map[string]orcaRouterPrice, len(prices))
	for _, price := range prices {
		if price.ModelName != "" {
			priceByID[price.ModelName] = price
		}
	}
	models := make([]catwalk.Model, 0, len(list.Data))
	listed := make(map[string]bool, len(list.Data))
	for _, entry := range list.Data {
		if entry.ID == "" || !orcaRouterChat(entry) {
			continue
		}
		listed[entry.ID] = true
		if price, ok := priceByID[entry.ID]; ok {
			entry = mergeOrcaRouterPriceMeta(entry, price)
		}
		models = append(models, orcaRouterCatwalkModel(entry, effortIdx))
	}
	for _, price := range prices {
		if price.ModelName == "" || listed[price.ModelName] || !slices.Contains(price.SupportedParameters, "tools") {
			continue
		}
		listed[price.ModelName] = true
		entry := orcaRouterModelFromPrice(price)
		model := orcaRouterCatwalkModel(entry, effortIdx)
		if p, ok := orcaRouterPriceToPricing(price); ok {
			model.Pricing = p
		}
		models = append(models, model)
	}
	return models, nil
}

// orcaRouterPriceToPricing converts one per-token /api/pricing entry into
// per-million-token rates, keeping explicit $0 free models while skipping
// per-request (quota_type != 0) or negative entries.
func orcaRouterPriceToPricing(price orcaRouterPrice) (catwalk.Pricing, bool) {
	if price.QuotaType != 0 || price.ModelRatio < 0 {
		return catwalk.Pricing{}, false
	}
	in := price.ModelRatio * 2
	return catwalk.Pricing{
		Input:    in,
		Output:   in * max(price.CompletionRatio, 0),
		CacheHit: in * max(price.CacheRatio, 0),
	}, true
}

// orcaRouterModelHasPricing reports whether a /models entry states an explicit
// non-negative token price (including "0" for free models), as opposed to
// omitting pricing or using "-1" on a dynamic router.
func orcaRouterModelHasPricing(entry openRouterModel) bool {
	prompt := strings.TrimSpace(entry.Pricing.Prompt)
	completion := strings.TrimSpace(entry.Pricing.Completion)
	if prompt == "" && completion == "" {
		return false
	}
	for _, raw := range []string{prompt, completion} {
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || v < 0 {
			return false
		}
	}
	return true
}

// readOrcaRouterLivePrices reads OrcaRouter's public /models and /api/pricing
// endpoints and indexes every per-token model's price by LivePriceKey.
func readOrcaRouterLivePrices(ctx context.Context, baseURL string) (map[string]catwalk.Pricing, error) {
	base := strings.TrimRight(baseURL, "/")
	var modelList struct {
		Data []orcaRouterModel `json:"data"`
	}
	if err := getJSON(ctx, base+"/models", &modelList); err != nil {
		return nil, err
	}
	var priceList struct {
		Data []orcaRouterPrice `json:"data"`
	}
	root := strings.TrimSuffix(base, "/v1")
	if err := getJSON(ctx, root+"/api/pricing", &priceList); err != nil {
		return nil, err
	}
	prices := make(map[string]catwalk.Pricing, len(modelList.Data)+len(priceList.Data))
	for _, entry := range modelList.Data {
		if entry.ID == "" || !orcaRouterModelHasPricing(entry.openRouterModel) {
			continue
		}
		prices[LivePriceKey(LivePriceVendorOrcaRouter, entry.ID)] = openRouterPricing(entry.openRouterModel)
	}
	for _, entry := range priceList.Data {
		if entry.ModelName == "" {
			continue
		}
		key := LivePriceKey(LivePriceVendorOrcaRouter, entry.ModelName)
		if _, exists := prices[key]; exists {
			continue
		}
		if p, ok := orcaRouterPriceToPricing(entry); ok {
			prices[key] = p
		}
	}
	return prices, nil
}

// orcaRouterPrices reads OrcaRouter's public price list, which sits beside
// the /v1 API. It only adds models, so any failure gives an empty list.
func orcaRouterPrices(ctx context.Context, baseURL, apiKey string, headers map[string]string, resolver Resolver) []orcaRouterPrice {
	resolvedBase, _ := resolver.ResolveValue(baseURL)
	resp, err := doRequest(ctx, http.MethodGet, strings.TrimSuffix(strings.TrimRight(resolvedBase, "/"), "/v1"), "/api/pricing", apiKey, headers, resolver, nil)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var list struct {
		Data []orcaRouterPrice `json:"data"`
	}
	if json.NewDecoder(resp.Body).Decode(&list) != nil {
		return nil
	}
	return list.Data
}

// orcaRouterModelFromPrice converts one /api/pricing entry into an
// orcaRouterModel so both endpoints share the same reasoning logic.
func orcaRouterModelFromPrice(price orcaRouterPrice) orcaRouterModel {
	var entry orcaRouterModel
	entry.ID = price.ModelName
	entry.Name = price.DisplayName
	entry.ContextLength = price.ContextLength
	entry.MaxCompletionTokens = price.MaxCompletionTokens
	entry.Architecture.InputModalities = price.InputModalities
	entry.SupportedParameters = price.SupportedParameters
	entry.Reasoning = price.Reasoning
	entry.SupportedEfforts = price.SupportedEfforts
	entry.DefaultEffort = price.DefaultEffort
	return entry
}

// orcaRouterReasoningMeta extracts explicit effort levels and reasoning
// support reported directly by an OrcaRouter entry.
func orcaRouterReasoningMeta(entry orcaRouterModel) (explicit []string, defaultEffort string, supportsReasoning bool) {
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
	supportsReasoning = len(explicit) > 0 ||
		entry.Reasoning != nil ||
		slices.Contains(entry.SupportedParameters, "reasoning") ||
		slices.Contains(entry.SupportedParameters, "reasoning_effort")
	return explicit, defaultEffort, supportsReasoning
}

// mergeOrcaRouterPriceMeta merges effort metadata from /api/pricing onto a
// /models entry when /models omits explicit levels or reasoning parameters.
func mergeOrcaRouterPriceMeta(entry orcaRouterModel, price orcaRouterPrice) orcaRouterModel {
	if entry.Reasoning == nil && price.Reasoning != nil {
		entry.Reasoning = price.Reasoning
	}
	if len(entry.SupportedEfforts) == 0 && len(price.SupportedEfforts) > 0 {
		entry.SupportedEfforts = price.SupportedEfforts
	}
	if entry.DefaultEffort == "" && price.DefaultEffort != "" {
		entry.DefaultEffort = price.DefaultEffort
	}
	for _, param := range price.SupportedParameters {
		if (param == "reasoning" || param == "reasoning_effort") && !slices.Contains(entry.SupportedParameters, param) {
			entry.SupportedParameters = append(entry.SupportedParameters, param)
		}
	}
	return entry
}

// readOrcaRouterLiveEfforts reads OrcaRouter's public /models and /api/pricing
// lists and indexes each model's provider-reported effort metadata by
// lowercased model ID. Both endpoints must succeed so a transient /api/pricing
// outage never wipes out locked OrcaCyber models from the cache.
func readOrcaRouterLiveEfforts(ctx context.Context, baseURL string) (map[string]LiveEffort, error) {
	base := strings.TrimRight(baseURL, "/")
	var modelList struct {
		Data []orcaRouterModel `json:"data"`
	}
	if err := getJSON(ctx, base+"/models", &modelList); err != nil {
		return nil, err
	}
	var priceList struct {
		Data []orcaRouterPrice `json:"data"`
	}
	root := strings.TrimSuffix(base, "/v1")
	if err := getJSON(ctx, root+"/api/pricing", &priceList); err != nil {
		return nil, err
	}

	efforts := make(map[string]LiveEffort, len(modelList.Data)+len(priceList.Data))
	record := func(entry orcaRouterModel) {
		id := strings.ToLower(strings.TrimSpace(entry.ID))
		if id == "" {
			return
		}
		explicit, def, supports := orcaRouterReasoningMeta(entry)
		levels, normDef := NormalizeEffortLevels(explicit, def)
		eff := LiveEffort{
			Levels:   levels,
			Default:  cmp.Or(normDef, strings.ToLower(strings.TrimSpace(def))),
			Thinking: supports,
		}
		if !supports && len(entry.SupportedParameters) > 0 {
			eff.ExplicitNone = true
		}
		if prev, exists := efforts[id]; exists {
			if len(prev.Levels) == 0 && len(eff.Levels) > 0 {
				prev.Levels = eff.Levels
				prev.Default = cmp.Or(eff.Default, prev.Default)
				prev.Thinking = true
				prev.ExplicitNone = false
			} else if eff.Thinking && !prev.Thinking {
				prev.Thinking = true
				prev.ExplicitNone = false
			}
			if prev.Default == "" && eff.Default != "" {
				prev.Default = eff.Default
			}
			efforts[id] = prev
			return
		}
		efforts[id] = eff
	}
	for _, entry := range modelList.Data {
		record(entry)
	}
	for _, price := range priceList.Data {
		record(orcaRouterModelFromPrice(price))
	}
	return efforts, nil
}

// orcaRouterCatwalkModel turns one OrcaRouter entry into a config entry:
// OpenRouter's conversion, OrcaRouter's own reply cap when top_provider has
// none, 200K when no size is listed, and dynamic effort levels (OrcaRouter's
// own list first, then the live OpenRouter public catalog, then backup
// Low/Medium/High/Max for thinking models without a match).
func orcaRouterCatwalkModel(entry orcaRouterModel, effortIdx *LiveEffortIndex) catwalk.Model {
	if entry.TopProvider.MaxCompletionTokens <= 0 {
		entry.TopProvider.MaxCompletionTokens = entry.MaxCompletionTokens
	}
	explicit, defaultEffort, supportsReasoning := orcaRouterReasoningMeta(entry)
	base := entry.openRouterModel
	base.Reasoning = nil
	model := openRouterCatwalkModel(base)
	model.ContextWindow = cmp.Or(model.ContextWindow, int64(200_000))
	model.Reasoning = resolveDynamicReasoning(
		explicit,
		defaultEffort,
		false,
		supportsReasoning,
		supportsReasoning,
		entry.ID,
		model.Name,
		effortIdx,
	)
	return model
}
