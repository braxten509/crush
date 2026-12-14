package config

import (
	"cmp"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
)

// OrcaRouterProviderID is OrcaRouter, an OpenAI-compatible router billed
// per use (owner, 2026-10-27). Like the Codex API it is always listed, key
// or not, so Settings → Accounts can add the key. Like OpenRouter its
// models are the ones saved from its catalog with the app's "+ Add model".
const OrcaRouterProviderID = "orcarouter"

const orcaRouterBaseURL = "https://api.orcarouter.ai/v1"

// listOrcaRouter is off in tests, so their provider lists hold only what
// they set up.
var listOrcaRouter = !testing.Testing()

// IsOrcaRouterProvider reports whether pc is an OrcaRouter account: the
// OrcaRouter entry, another account copied from it ("orcarouter-2"), or any
// entry that talks to orcarouter.ai.
func IsOrcaRouterProvider(pc ProviderConfig) bool {
	if pc.ID == OrcaRouterProviderID {
		return true
	}
	if n, ok := strings.CutPrefix(pc.ID, OrcaRouterProviderID+"-"); ok {
		if _, err := strconv.Atoi(n); err == nil {
			return true
		}
	}
	u, err := url.Parse(pc.BaseURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "orcarouter.ai" || strings.HasSuffix(host, ".orcarouter.ai")
}

// IsOpenRouterProvider reports whether pc is an OpenRouter account. Catwalk
// v3 no longer has an OpenRouter provider type (a v2 "openrouter" type is
// read as plain chat completions), so it is told by the provider ID: the
// OpenRouter entry, another account copied from it ("openrouter-2"), or any
// entry that talks to openrouter.ai. A config that still carries the old
// type value counts too.
func IsOpenRouterProvider(pc ProviderConfig) bool {
	const id = string(catwalk.InferenceProviderOpenRouter)
	if pc.ID == id || pc.Type == catwalk.Type(id) {
		return true
	}
	if n, ok := strings.CutPrefix(pc.ID, id+"-"); ok {
		if _, err := strconv.Atoi(n); err == nil {
			return true
		}
	}
	u, err := url.Parse(pc.BaseURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai")
}

// keepsWithoutModels reports whether a provider stays with no saved models:
// catalog providers take theirs from a catalog in the app, which
// shows its "+" there.
func keepsWithoutModels(pc ProviderConfig) bool {
	return IsTrustedRouterProvider(pc) || IsOpenRouterProvider(pc) || IsOrcaRouterProvider(pc) || IsObscurifyProvider(pc)
}

// IsObscurifyProvider recognizes the built-in account, copies and custom names.
func IsObscurifyProvider(pc ProviderConfig) bool {
	if isNumberedProviderID(pc.ID, "obscurify") {
		return true
	}
	u, err := url.Parse(pc.BaseURL)
	return err == nil && strings.EqualFold(u.Hostname(), "obscurify.ai")
}

// addCatalogProvider keeps saved accounts and leaves model selection to "+ Add model".
func (c *Config) addCatalogProvider(providerID, name, baseURL string, matches func(ProviderConfig) bool) {
	if cfg, _ := c.Providers.Get(providerID); !cfg.Disable {
		cfg.Name = cmp.Or(cfg.Name, name)
		c.Providers.Set(providerID, cfg)
	}
	off := false
	for id, pc := range c.Providers.Seq2() {
		pc.ID = id
		if pc.Disable || !matches(pc) {
			continue
		}
		pc.Type = catwalk.TypeCompletions
		pc.BaseURL = cmp.Or(pc.BaseURL, baseURL)
		if IsTrustedRouterProvider(pc) {
			pc.BaseURL = TrustedRouterURL
		}
		pc.AutoDiscoverModels = &off
		c.Providers.Set(id, pc)
	}
}
