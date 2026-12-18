package agent

import (
	"log/slog"
	"math"
	"strconv"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openrouter"

	"github.com/charmbracelet/crush/internal/agent/hyper"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/session"
)

func (a *sessionAgent) openrouterCost(metadata fantasy.ProviderMetadata) *float64 {
	if openrouterMetadata, ok := metadata[openrouter.Name]; ok {
		if opts, ok := openrouterMetadata.(*openrouter.ProviderMetadata); ok {
			return &opts.Usage.Cost
		}
	}
	if openaiMeta, ok := metadata[openai.Name]; ok {
		if pm, ok := openaiMeta.(*openai.ProviderMetadata); ok {
			return usageReportedCost(pm)
		}
	}
	return nil
}

// usageReportedCost returns a provider-reported dollar cost from OpenAI-style
// usage extra fields (OrcaRouter's cost_usd, or OpenRouter-style cost), or nil
// when absent or invalid.
func usageReportedCost(pm *openai.ProviderMetadata) *float64 {
	for _, key := range []string{"cost_usd", "cost"} {
		var cost *float64
		if pm.ExtraField(key, &cost) && cost != nil && !math.IsNaN(*cost) && !math.IsInf(*cost, 0) && *cost >= 0 {
			return cost
		}
		if parsed := extraFieldFloat(pm, key); parsed != nil && !math.IsNaN(*parsed) && !math.IsInf(*parsed, 0) && *parsed >= 0 {
			return parsed
		}
	}
	return nil
}

// stepsOpenrouterCost sums the OpenRouter-reported cost of every step, or
// returns nil when no step reported one.
func (a *sessionAgent) stepsOpenrouterCost(steps []fantasy.StepResult) *float64 {
	var openrouterCost *float64
	for _, step := range steps {
		stepCost := a.openrouterCost(step.ProviderMetadata)
		if stepCost != nil {
			newCost := *stepCost
			if openrouterCost != nil {
				newCost += *openrouterCost
			}
			openrouterCost = &newCost
		}
	}
	return openrouterCost
}

// extractPrismModel returns the ID and name of the model that actually
// served the turn, as reported by the Hyper Prism model router headers,
// or empty strings when the turn was not routed through a Prism model.
func extractPrismModel(metadata fantasy.ProviderMetadata) (modelID, modelName string) {
	openaiMeta, ok := metadata[openai.Name]
	if !ok {
		return "", ""
	}
	pm, ok := openaiMeta.(*openai.ProviderMetadata)
	if !ok {
		return "", ""
	}
	_ = pm.ExtraField(hyper.PrismModelIDField, &modelID)
	_ = pm.ExtraField(hyper.PrismModelNameField, &modelName)
	return modelID, modelName
}

// extractPrismSavings returns the hypercredit and dollar savings from
// routing the turn through the Hyper Prism model router, as reported by
// its savings trailers, or nil when not reported or malformed.
func extractPrismSavings(metadata fantasy.ProviderMetadata) (hypercredits, dollars *float64) {
	openaiMeta, ok := metadata[openai.Name]
	if !ok {
		return nil, nil
	}
	pm, ok := openaiMeta.(*openai.ProviderMetadata)
	if !ok {
		return nil, nil
	}
	return extraFieldFloat(pm, hyper.PrismHypercreditSavingsField), extraFieldFloat(pm, hyper.PrismDollarSavingsField)
}

func extraFieldFloat(pm *openai.ProviderMetadata, key string) *float64 {
	var value string
	if !pm.ExtraField(key, &value) {
		return nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		slog.Warn("Could not parse Prism savings", "key", key, "value", value, "error", err)
		return nil
	}
	return &parsed
}

// modelForStepCost is the model a step is priced at: for a Hyper chat routed
// by Prism, the model that actually served the step, keeping the chat's own
// selection; otherwise the chat's model.
func (a *sessionAgent) modelForStepCost(model Model, metadata fantasy.ProviderMetadata) Model {
	if model.ModelCfg.Provider != hyper.Name || a.cfg == nil {
		return model
	}
	routedModelID, _ := extractPrismModel(metadata)
	if routedModelID == "" {
		return model
	}
	cfg := a.cfg.Config()
	if cfg == nil {
		return model
	}
	routedModel := cfg.GetModel(hyper.Name, routedModelID)
	if routedModel == nil {
		return model
	}
	model.CatwalkCfg = *routedModel
	return model
}

// hyperStepsCost prices a Hyper response step by step at the models Prism
// routed each step to, or returns nil for any other provider.
func (a *sessionAgent) hyperStepsCost(model Model, steps []fantasy.StepResult) *float64 {
	if model.ModelCfg.Provider != hyper.Name || len(steps) == 0 {
		return nil
	}
	var cost float64
	for _, step := range steps {
		pricingModel := a.modelForStepCost(model, step.ProviderMetadata)
		cost += requestCost(pricingModel.CatwalkCfg, step.Usage)
	}
	return &cost
}

// usageCost prices usage in every token bucket at the given rates.
func usageCost(pricing catwalk.Pricing, usage fantasy.Usage) float64 {
	return pricing.CacheCreate/1e6*float64(usage.CacheCreationTokens) +
		pricing.CacheHit/1e6*float64(usage.CacheReadTokens) +
		pricing.Input/1e6*float64(usage.InputTokens) +
		pricing.Output/1e6*float64(usage.OutputTokens)
}

// requestCost prices one request at the model's rates, at its long-context
// price when the request was big enough to be billed at it.
func requestCost(m catwalk.Model, usage fantasy.Usage) float64 {
	return usageCost(config.PriceForRequest(m, contextTokens(usage)).Pricing, usage)
}

// ownUsage is usage in the disjoint buckets the rest of Crush reads: Google
// counts the tokens it served from its cache inside the prompt count as
// well (promptTokenCount includes cachedContentTokenCount), so a Gemini
// chat's cached tokens were billed twice, once at the full input price,
// and its context read high (owner, 2026-11-15: a $2-3 chat showed $21).
func ownUsage(model Model, usage fantasy.Usage) fantasy.Usage {
	if model.Model != nil && model.Model.Provider() == google.Name {
		usage.InputTokens -= min(usage.CacheReadTokens, usage.InputTokens)
	}
	return usage
}

func (a *sessionAgent) updateSessionUsage(model Model, session *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool) {
	usage = ownUsage(model, usage)
	if !usageIsZero(usage) {
		session.EstimatedUsage = estimated
	}

	cost := requestCost(model.CatwalkCfg, usage)

	if !estimated {
		a.eventTokensUsed(session.ID, model, usage, cost)
	}

	if estimated {
		cost = 0
	} else {
		// Use override cost if available (e.g., from OpenRouter or Hyper Prism).
		if overrideCost != nil {
			cost = *overrideCost
		}

		// Skip cost accumulation
		if model.FlatRate {
			cost = 0
		}
	}

	session.Cost += cost
	updateSessionTokenCounters(session, usage)
}

// contextTokens returns the size of the prompt the provider processed for
// a step. Providers with prompt caching (Anthropic, Bedrock, Vercel) report
// the prompt as three disjoint buckets: tokens served from cache, tokens
// newly written to the cache, and the uncached remainder. All three occupy
// the context window, so all three count. Providers without cache writes
// leave CacheCreationTokens at zero, and the OpenAI-style providers already
// subtract cached tokens from InputTokens, so nothing is counted twice.
func contextTokens(usage fantasy.Usage) int64 {
	return usage.InputTokens + usage.CacheReadTokens + usage.CacheCreationTokens
}

func updateSessionTokenCounters(session *session.Session, usage fantasy.Usage) {
	if usage.OutputTokens != 0 {
		session.CompletionTokens = usage.OutputTokens
	}
	if promptTokens := contextTokens(usage); promptTokens != 0 {
		session.PromptTokens = promptTokens
	}
}
