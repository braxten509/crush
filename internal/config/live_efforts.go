package config

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/discover"
)

// Every online API model's effort levels come from a live source when one
// exists: the service's own catalog first, then OpenRouter's live public model
// list (matched by ID or base model name, excluding OpenRouter gateway
// wildcards), and Low/Medium/High/Max as backup when a service marks a model
// as thinking without naming specific levels. Saved models from "+ Add model"
// providers (OrcaRouter, OpenRouter, Obscurify, TrustedRouter) refresh through
// this same pass on config load.

// liveEffortsPath is where the last read of live model effort levels is saved,
// next to the discovery cache dir; empty when that cache is off.
func liveEffortsPath(discoveryDir string) string {
	if discoveryDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(discoveryDir), "live_efforts.json")
}

// applyLiveEfforts updates online API providers' models with live effort
// levels from live_efforts.json, falling back to Catwalk's native maker
// entries before the first live refresh completes. It runs once the whole
// provider list is built so every configured provider goes through it.
func (s *providerSetup) applyLiveEfforts() {
	live := discover.LiveEfforts(liveEffortsPath(s.discoveryDir))
	var liveIdx *discover.LiveEffortIndex
	if live != nil && len(live.OpenRouter) > 0 {
		liveIdx = discover.BuildEffortIndex(live.OpenRouter)
	}
	catalogIdx := discover.BuildEffortIndexFromCatalog(s.catalog)
	if live == nil && catalogIdx == nil {
		return
	}
	for id, providerConfig := range s.cfg.Providers.Seq2() {
		models, changed := liveEffortModels(id, providerConfig, s.resolver, live, liveIdx, catalogIdx)
		if !changed {
			continue
		}
		providerConfig.Models = models
		s.cfg.Providers.Set(id, providerConfig)
	}
}

var legacyOrcaFixedEfforts = []string{"low", "medium", "high"}

var googleThinkingLevels = map[string]bool{
	"minimal": true,
	"low":     true,
	"medium":  true,
	"high":    true,
	"xhigh":   true,
}

func resolvedProviderIdentity(id string, pc ProviderConfig, resolver VariableResolver) ProviderConfig {
	out := pc
	if out.ID == "" {
		out.ID = id
	}
	if resolver != nil {
		if resolved, err := resolver.ResolveValue(out.BaseURL); err == nil && strings.TrimSpace(resolved) != "" {
			out.BaseURL = strings.TrimSpace(resolved)
		}
	}
	return out
}

func liveEffortModels(
	id string,
	pc ProviderConfig,
	resolver VariableResolver,
	live *discover.LiveEffortCatalog,
	liveIdx, catalogIdx *discover.LiveEffortIndex,
) ([]catwalk.Model, bool) {
	if pc.Disable || IsCLIProviderType(pc.Type) || id == "local" || IsTinfoilProvider(pc) {
		return pc.Models, false
	}
	// Anthropic's direct API has its own /v1/models capability schema and
	// Catwalk entries (for example Haiku 4.5 does not take Anthropic effort
	// levels even though OpenRouter translates effort to token budgets for it).
	if id == string(catwalk.InferenceProviderAnthropic) {
		return pc.Models, false
	}

	ident := resolvedProviderIdentity(id, pc, resolver)
	var models []catwalk.Model
	for i, model := range pc.Models {
		updated, ok := resolveLiveModelReasoning(id, ident, resolver, model, live, liveIdx, catalogIdx)
		if !ok || sameReasoning(model.Reasoning, updated) {
			continue
		}
		if models == nil {
			models = slices.Clone(pc.Models)
		}
		models[i].Reasoning = updated
	}
	if models == nil {
		return pc.Models, false
	}
	return models, true
}

func resolveLiveModelReasoning(
	id string,
	ident ProviderConfig,
	resolver VariableResolver,
	model catwalk.Model,
	live *discover.LiveEffortCatalog,
	liveIdx, catalogIdx *discover.LiveEffortIndex,
) (catwalk.Reasoning, bool) {
	switch {
	case IsOpenRouterProvider(ident):
		if liveIdx == nil {
			return catwalk.Reasoning{}, false
		}
		eff, ok := liveIdx.LookupExact(model.ID)
		if !ok || len(eff.Levels) == 0 {
			return catwalk.Reasoning{}, false
		}
		return updatedReasoning(model.Reasoning, eff.Levels, eff.Default), true

	case IsOrcaRouterProvider(ident):
		return resolveRouterModelReasoning(discover.LiveEffortVendorOrcaRouter, model, live, liveIdx, catalogIdx, false)

	case IsTrustedRouterProvider(ident):
		return resolveRouterModelReasoning(discover.LiveEffortVendorTrustedRouter, model, live, liveIdx, catalogIdx, true)

	case IsObscurifyProvider(ident):
		return resolveRouterModelReasoning(discover.LiveEffortVendorObscurify, model, live, liveIdx, catalogIdx, true)

	case id == string(catwalk.InferenceProviderGemini) || providerMaker(id, ident, resolver) == "google":
		if liveIdx == nil || strings.HasPrefix(strings.ToLower(model.ID), "gemini-2") || model.Reasoning.Thinking == catwalk.ThinkingNever {
			return catwalk.Reasoning{}, false
		}
		eff, ok := liveIdx.Lookup("google", model.ID, model.Name)
		if !ok || len(eff.Levels) == 0 {
			return catwalk.Reasoning{}, false
		}
		levels := make([]string, 0, len(eff.Levels)+1)
		for _, lvl := range eff.Levels {
			if googleThinkingLevels[lvl] {
				levels = append(levels, lvl)
			}
		}
		if strings.HasPrefix(strings.ToLower(model.ID), "gemini-4") && len(levels) > 0 && !slices.Contains(levels, "xhigh") {
			levels = append(levels, "xhigh")
		}
		norm, def := discover.NormalizeEffortLevels(levels, eff.Default)
		if len(norm) == 0 {
			return catwalk.Reasoning{}, false
		}
		return updatedReasoning(model.Reasoning, norm, def), true

	case id == CodexAPIProviderID:
		if liveIdx == nil {
			return catwalk.Reasoning{}, false
		}
		lookupID, _ := CodexAPIRequestModel(model.ID)
		eff, ok := liveIdx.Lookup("openai", lookupID, model.Name)
		if !ok || len(eff.Levels) == 0 {
			return catwalk.Reasoning{}, false
		}
		return updatedReasoning(model.Reasoning, eff.Levels, eff.Default), true

	case id == AbacusProviderID:
		// Abacus's own /models endpoint is authoritative when it returns
		// reasoning_levels; only fill missing levels for thinking models.
		if liveIdx == nil || !model.CanReason() || len(model.Reasoning.EffortLevels) > 0 {
			return catwalk.Reasoning{}, false
		}
		eff, ok := liveIdx.Lookup("", model.ID, model.Name)
		if !ok || len(eff.Levels) == 0 {
			return catwalk.Reasoning{}, false
		}
		return updatedReasoning(model.Reasoning, eff.Levels, eff.Default), true
	}

	// Respect explicit non-thinking models so they never gain effort levels.
	if model.Reasoning.Thinking == catwalk.ThinkingNever {
		return catwalk.Reasoning{}, false
	}

	// Native maker providers (OpenAI, DeepSeek, xAI, Z.ai, Moonshot, MiniMax,
	// Mistral) match strictly within their vendor namespace.
	if vendor := effortMakerVendor(id, ident, resolver); vendor != "" {
		if liveIdx == nil {
			return catwalk.Reasoning{}, false
		}
		eff, ok := liveIdx.Lookup(vendor, model.ID, model.Name)
		if !ok || len(eff.Levels) == 0 {
			return catwalk.Reasoning{}, false
		}
		return updatedReasoning(model.Reasoning, eff.Levels, eff.Default), true
	}

	// Other online API providers (Command Code API, DeepInfra, custom
	// OpenAI-compatible hosts) match against OpenRouter's live public catalog,
	// or Catwalk's native makers when the model currently has no levels at all.
	if liveIdx != nil {
		if eff, ok := liveIdx.Lookup("", model.ID, model.Name); ok && len(eff.Levels) > 0 {
			return updatedReasoning(model.Reasoning, eff.Levels, eff.Default), true
		}
	}
	if len(model.Reasoning.EffortLevels) == 0 && catalogIdx != nil {
		if eff, ok := catalogIdx.Lookup("", model.ID, model.Name); ok && len(eff.Levels) > 0 {
			return updatedReasoning(model.Reasoning, eff.Levels, eff.Default), true
		}
	}
	return catwalk.Reasoning{}, false
}

func resolveRouterModelReasoning(
	vendor string,
	model catwalk.Model,
	live *discover.LiveEffortCatalog,
	liveIdx, catalogIdx *discover.LiveEffortIndex,
	allowUnmarkedLookup bool,
) (catwalk.Reasoning, bool) {
	var (
		provEntry discover.LiveEffort
		hasProv   bool
	)
	if live != nil && live.Provider != nil {
		provEntry, hasProv = live.Provider[vendor][strings.ToLower(strings.TrimSpace(model.ID))]
	}

	if hasProv && provEntry.ExplicitNone {
		if len(model.Reasoning.EffortLevels) > 0 || model.Reasoning.DefaultEffortLevel != "" {
			cleared := model.Reasoning
			cleared.EffortLevels = nil
			cleared.DefaultEffortLevel = ""
			return cleared, true
		}
		return catwalk.Reasoning{}, false
	}
	if hasProv && len(provEntry.Levels) > 0 {
		return updatedReasoning(model.Reasoning, provEntry.Levels, provEntry.Default), true
	}

	thinkingTag := vendor == discover.LiveEffortVendorObscurify && strings.HasSuffix(strings.ToLower(model.ID), ":thinking")
	supportsReasoning := (hasProv && provEntry.Thinking) || thinkingTag || model.CanReason()
	allowLookup := supportsReasoning || allowUnmarkedLookup

	if allowLookup {
		if liveIdx != nil {
			if eff, ok := liveIdx.Lookup("", model.ID, model.Name); ok && len(eff.Levels) > 0 {
				levels, def := discover.NormalizeEffortLevels(eff.Levels, cmp.Or(provEntry.Default, eff.Default))
				if len(levels) > 0 {
					return updatedReasoning(model.Reasoning, levels, def), true
				}
			}
		}
		if catalogIdx != nil {
			if eff, ok := catalogIdx.Lookup("", model.ID, model.Name); ok && len(eff.Levels) > 0 {
				levels, def := discover.NormalizeEffortLevels(eff.Levels, cmp.Or(provEntry.Default, eff.Default))
				if len(levels) > 0 {
					return updatedReasoning(model.Reasoning, levels, def), true
				}
			}
		}
	}

	if supportsReasoning {
		existing := model.ReasoningEffortLevels()
		if len(existing) == 0 || slices.Equal(existing, legacyOrcaFixedEfforts) {
			levels, def := discover.NormalizeEffortLevels(discover.FallbackEffortLevels(), cmp.Or(provEntry.Default, discover.FallbackDefaultEffort))
			return updatedReasoning(model.Reasoning, levels, def), true
		}
	}
	return catwalk.Reasoning{}, false
}

func effortMakerVendor(id string, pc ProviderConfig, resolver VariableResolver) string {
	if vendor := providerMaker(id, pc, resolver); vendor != "" {
		return vendor
	}
	switch id {
	case string(catwalk.InferenceProviderZAI), "zhipu", "zhipu-coding":
		return "z-ai"
	case string(catwalk.InferenceProviderDeepSeek):
		return "deepseek"
	case string(catwalk.InferenceProviderXAI):
		return "x-ai"
	case string(catwalk.InferenceProviderMiniMax), string(catwalk.InferenceProviderMiniMaxChina):
		return "minimax"
	case "moonshot", "moonshotai":
		return "moonshotai"
	}
	return ""
}

func updatedReasoning(prev catwalk.Reasoning, levels []string, defaultEffort string) catwalk.Reasoning {
	thinking := prev.Thinking
	if thinking == "" || thinking == catwalk.ThinkingNever {
		thinking = catwalk.ThinkingToggleable
	}
	return catwalk.Reasoning{
		Thinking:           thinking,
		EffortLevels:       catwalk.NewEffortLevels(levels...),
		DefaultEffortLevel: defaultEffort,
	}
}

func sameReasoning(a, b catwalk.Reasoning) bool {
	if a.Thinking != b.Thinking || a.DefaultEffortLevel != b.DefaultEffortLevel || len(a.EffortLevels) != len(b.EffortLevels) {
		return false
	}
	for i := range a.EffortLevels {
		if a.EffortLevels[i] != b.EffortLevels[i] {
			return false
		}
	}
	return true
}

// liveEffortVendors lists the router public catalogs that need live effort
// refreshes for the providers currently enabled in c.
func (c *Config) liveEffortVendors(resolver VariableResolver) []string {
	var vendors []string
	add := func(v string) {
		if !slices.Contains(vendors, v) {
			vendors = append(vendors, v)
		}
	}
	for id, pc := range c.Providers.Seq2() {
		if pc.Disable {
			continue
		}
		ident := resolvedProviderIdentity(id, pc, resolver)
		switch {
		case IsOrcaRouterProvider(ident):
			add(discover.LiveEffortVendorOrcaRouter)
		case IsTrustedRouterProvider(ident):
			add(discover.LiveEffortVendorTrustedRouter)
		case IsObscurifyProvider(ident):
			add(discover.LiveEffortVendorObscurify)
		}
	}
	return vendors
}

// SyncLiveEfforts updates live_efforts.json without reloading the store, for
// callers that already follow up with ReloadFromDisk (such as RefreshProviders).
func (s *ConfigStore) SyncLiveEfforts(ctx context.Context, force bool) error {
	s.writeMu.RLock()
	resolver := s.resolver
	s.writeMu.RUnlock()

	path := liveEffortsPath(s.discoveryCacheDir())
	vendors := s.Config().liveEffortVendors(resolver)
	_, err := discover.RefreshLiveEfforts(ctx, path, vendors, force)
	return err
}

// RefreshLiveEfforts forces a fresh read of OpenRouter's public effort list
// and any configured router catalogs, then reloads the config from disk when
// anything changed.
func (s *ConfigStore) RefreshLiveEfforts(ctx context.Context) (bool, error) {
	s.writeMu.RLock()
	resolver := s.resolver
	s.writeMu.RUnlock()

	path := liveEffortsPath(s.discoveryCacheDir())
	vendors := s.Config().liveEffortVendors(resolver)
	changed, err := discover.RefreshLiveEfforts(ctx, path, vendors, true)
	if !changed {
		return false, err
	}
	if reloadErr := s.reloadAfterRefresh(ctx); reloadErr != nil {
		return true, reloadErr
	}
	return true, err
}
