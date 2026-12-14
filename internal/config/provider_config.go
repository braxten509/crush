package config

import (
	"maps"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/config/providers"
	"github.com/charmbracelet/crush/internal/oauth"
	"github.com/charmbracelet/crush/internal/oauth/copilot"
)

type ProviderConfig struct {
	// The provider's id.
	ID string `json:"id,omitempty" jsonschema:"description=Unique identifier for the provider,example=openai"`
	// The provider's name, used for display purposes.
	Name string `json:"name,omitempty" jsonschema:"description=Human-readable name for the provider,example=OpenAI"`
	// The provider's API endpoint.
	BaseURL string `json:"base_url,omitempty" jsonschema:"description=Base URL for the provider's API,format=uri,example=https://api.openai.com/v1"`
	// The provider type, e.g. "openai", "anthropic", etc. if empty it defaults to openai.
	Type catwalk.Type `json:"type,omitempty" jsonschema:"description=Provider type that determines the API format,default=openai"`
	// The provider's API key.
	APIKey string `json:"api_key,omitempty" jsonschema:"description=API key for authentication with the provider,example=$OPENAI_API_KEY"`
	// The original API key template before resolution (for re-resolution on auth errors).
	APIKeyTemplate string `json:"-"`
	// OAuthToken for providers that use OAuth2 authentication.
	OAuthToken *oauth.Token `json:"oauth,omitempty" jsonschema:"description=OAuth2 token for authentication with the provider"`
	// Marks the provider as disabled.
	Disable bool `json:"disable,omitempty" jsonschema:"description=Whether this provider is disabled,default=false"`

	// Custom system prompt prefix.
	SystemPromptPrefix string `json:"system_prompt_prefix,omitempty" jsonschema:"description=Custom prefix to add to system prompts for this provider"`

	// Extra headers to send with each request to the provider. Values
	// run through shell expansion at config-load time, so $VAR and
	// $(cmd) work the same way they do in MCP headers. A header whose
	// value resolves to the empty string (unset bare $VAR under
	// lenient nounset, $(echo), or literal "") is omitted from the
	// outgoing request rather than sent as "Header:".
	ExtraHeaders map[string]string `json:"extra_headers,omitempty" jsonschema:"description=Additional HTTP headers to send with requests"`
	// ExtraBody is merged verbatim into OpenAI-compatible request
	// bodies. String values are NOT shell-expanded: this is a plain
	// JSON passthrough so that arbitrary provider-extension fields
	// (numbers, nested objects, booleans) round-trip without a
	// recursive walker guessing at intent. If you need an env-var-
	// driven value at request time, put it in extra_headers, or in
	// the provider's top-level api_key / base_url, all of which do
	// expand.
	ExtraBody map[string]any `json:"extra_body,omitempty" jsonschema:"description=Additional fields to include in request bodies\\, only works with openai-compatible providers"`

	ProviderOptions map[string]any `json:"provider_options,omitempty" jsonschema:"description=Additional provider-specific options for this provider"`

	// Used to pass extra parameters to the provider.
	ExtraParams map[string]string `json:"-"`

	// AWSAuthRefresh is a shell command run when Bedrock returns a
	// credential error. Output is discarded to avoid corrupting the TUI.
	AWSAuthRefresh string `json:"aws_auth_refresh,omitempty" jsonschema:"description=Shell command to run when AWS credentials expire (Bedrock only)."`

	// Skip cost accumulation for this provider when using subscription or flat rate billing.
	FlatRate bool `json:"flat_rate,omitempty" jsonschema:"description=Flat-rate mode for this provider"`

	// AutoDiscoverModels controls model discovery via /v1/models endpoint.
	// When Models is empty and this is nil or true, Crush auto-discovers
	// models. When true and Models is non-empty, discovered models are
	// merged in (user-specified models take precedence). When false,
	// only explicitly listed models are used.
	AutoDiscoverModels *bool `json:"discover_models,omitempty" jsonschema:"description=Auto-discover models from /v1/models endpoint. When true with existing models they are merged (yours win),default=true"`

	// CheapestHost asks OpenRouter for the cheapest host that fits the
	// account's own settings (provider sort "price"); unset means on
	// (owner, 2026-10-22).
	CheapestHost *bool `json:"cheapest_host,omitempty" jsonschema:"description=OpenRouter only: route each request to the cheapest host first,default=true"`

	// QualityFloor refuses OpenRouter hosts compressed below FP8 (owner,
	// 2026-10-22): only fp8, mxfp8, fp16, bf16 and fp32 hosts answer, and
	// hosts that do not say their precision stay allowed. Unset means on.
	QualityFloor *bool `json:"quality_floor,omitempty" jsonschema:"description=OpenRouter only: refuse hosts compressed below FP8,default=true"`

	// ZeroDataRetention asks Command Code to route requests only to hosts
	// that do not store prompts (x-cmd-zdr: 1). Unset means off.
	ZeroDataRetention *bool `json:"zero_data_retention,omitempty" jsonschema:"description=Command Code only: require zero-data-retention hosts,default=false"`

	// The provider models
	Models []catwalk.Model `json:"models,omitempty" jsonschema:"description=List of models available from this provider"`

	// DynamicModels marks that Models came from the provider's own live
	// model list, so pickers show only Models instead of merging the
	// fixed catalog beneath them.
	DynamicModels bool `json:"dynamic_models,omitempty" jsonschema:"-"`

	// ChatGPTModels lists the models the ChatGPT (Codex) backend grants
	// when the provider is authenticated with a ChatGPT account. It is
	// the provider's whole catalog in that case: the API-key models in
	// Models are not served by the subscription.
	ChatGPTModels []catwalk.Model `json:"chatgpt_models,omitempty" jsonschema:"-"`

	// GrokModels lists the models the Grok plan grants when the provider
	// is authenticated with a Grok account. Like ChatGPTModels, it is
	// the provider's whole catalog in that case.
	GrokModels []catwalk.Model `json:"grok_models,omitempty" jsonschema:"-"`
}

// AvailableModels returns the catalog served by the provider's active
// credentials. It is UsableModels under the name the fork's callers use.
func (p ProviderConfig) AvailableModels() []catwalk.Model {
	return p.UsableModels()
}

// UsableModels returns the models the current credential can serve: a
// ChatGPT or Grok login only reaches its subscription's models.
func (p ProviderConfig) UsableModels() []catwalk.Model {
	if models, ok := p.SubscriptionModels(); ok {
		return models
	}
	return p.Models
}

// SubscriptionModels returns the models a ChatGPT or Grok login grants, and
// whether the provider is signed in with one at all.
func (p ProviderConfig) SubscriptionModels() ([]catwalk.Model, bool) {
	if p.OAuthToken == nil {
		return nil, false
	}
	switch catwalk.InferenceProvider(p.ID) {
	case catwalk.InferenceProviderOpenAI:
		return p.ChatGPTModels, true
	case catwalk.InferenceProviderXAI:
		return p.GrokModels, true
	}
	return nil, false
}

// ToProvider converts the [ProviderConfig] to a [catwalk.Provider].
func (c *ProviderConfig) ToProvider() catwalk.Provider {
	return catwalk.Provider{
		Name:   c.Name,
		ID:     catwalk.InferenceProvider(c.ID),
		Models: c.Models,
	}
}

func (c *ProviderConfig) SetupGitHubCopilot() {
	maps.Copy(c.ExtraHeaders, copilot.Headers())
}

// HasAPIKey reports whether the provider's api_key resolves to a usable
// credential. The stored value is often an unresolved template like
// $OPENAI_API_KEY, which is not a credential until the variable exists.
func (c *ProviderConfig) HasAPIKey(resolver VariableResolver) bool {
	if c.APIKey == "" {
		return false
	}
	v, err := resolver.ResolveValue(c.APIKey)
	return err == nil && v != ""
}

// MissingKey reports whether c is an API provider that needs a key and has
// none: an api_key that does not resolve, or one of the always-listed
// providers (Codex API, Tinfoil, OrcaRouter, Command Code) with no key. The
// model pickers hide these (owner, 2026-12-08); agent CLIs, sign-ins and
// keyless local servers stay.
func (c *ProviderConfig) MissingKey(resolver VariableResolver) bool {
	if IsCLIProviderType(c.Type) || c.OAuthToken != nil || c.HasAPIKey(resolver) {
		return false
	}
	return c.APIKey != "" || c.ID == CodexAPIProviderID || IsTrustedRouterProvider(*c) || IsTinfoilProvider(*c) || IsOrcaRouterProvider(*c) || IsObscurifyProvider(*c) || IsCommandCodeProvider(*c)
}

// TestConnection checks that the provider accepts its API key. See
// providers.TestConnection.
func (c *ProviderConfig) TestConnection(resolver VariableResolver) error {
	return providers.TestConnection(providers.Endpoint{
		ID:           c.ID,
		Type:         c.Type,
		APIKey:       c.APIKey,
		BaseURL:      c.BaseURL,
		ExtraHeaders: c.ExtraHeaders,
	}, resolver)
}

// CheapestHostOn reports whether OpenRouter is asked for the cheapest host.
func (p ProviderConfig) CheapestHostOn() bool {
	return p.CheapestHost == nil || *p.CheapestHost
}

// QualityFloorOn reports whether OpenRouter is asked to refuse hosts
// compressed below FP8.
func (p ProviderConfig) QualityFloorOn() bool {
	return p.QualityFloor == nil || *p.QualityFloor
}

// ZeroDataRetentionOn reports whether Command Code is asked to use only
// zero-data-retention hosts.
func (p ProviderConfig) ZeroDataRetentionOn() bool {
	return p.ZeroDataRetention != nil && *p.ZeroDataRetention
}
