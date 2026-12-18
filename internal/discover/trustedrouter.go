// TrustedRouter lists a model only when at least one host meets all three
// requirements together: verified compute, encryption and zero retention.
package discover

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"charm.land/catwalk/v3/pkg/catwalk"
)

type trustedRouterCapabilities struct {
	Tools           *bool     `json:"tools"`
	ReasoningEffort *[]string `json:"reasoning_effort"`
}

type trustedRouterEndpoint struct {
	Tier         int                       `json:"privacy_tier"`
	Slug         string                    `json:"provider_slug"`
	Provider     string                    `json:"provider"`
	Parameters   []string                  `json:"supported_parameters"`
	Capabilities trustedRouterCapabilities `json:"capabilities"`
}

type trustedRouterEntry struct {
	openRouterModel
	Router struct {
		Capabilities trustedRouterCapabilities `json:"capabilities"`
		Endpoints    []trustedRouterEndpoint   `json:"endpoints"`
	} `json:"trustedrouter"`
}

// TrustedRouterCatalog reads public route metadata without sending an API key.
func TrustedRouterCatalog(ctx context.Context) ([]catwalk.Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.trustedrouter.com/v1/models?include=endpoints", nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TrustedRouter catalog: %s", resp.Status)
	}
	effortIdx := cachedOrFetchOpenRouterEfforts(ctx)
	return trustedRouterModelsWithEfforts(io.LimitReader(resp.Body, 32<<20), effortIdx)
}

func trustedRouterModels(r io.Reader) ([]catwalk.Model, error) {
	return trustedRouterModelsWithEfforts(r, nil)
}

// trustedRouterReasoningMeta inspects both the OpenRouter-shaped reasoning
// block and TrustedRouter's own capabilities.reasoning_effort declarations on
// the model and its verified endpoints. When multiple verified endpoints
// declare capabilities.reasoning_effort, their intersection is used so every
// eligible host accepts every offered level; an explicit empty array ([])
// marks that the route rejects reasoning_effort.
func trustedRouterReasoningMeta(m trustedRouterEntry, verified []trustedRouterEndpoint) (explicit []string, defaultEffort string, explicitNone, supportsReasoning bool) {
	if m.Reasoning != nil {
		explicit = m.Reasoning.SupportedEfforts
		defaultEffort = m.Reasoning.DefaultEffort
	}
	var (
		epCommon   []string
		epDeclared bool
		epHasParam bool
	)
	for _, ep := range verified {
		if slices.Contains(ep.Parameters, "reasoning") || slices.Contains(ep.Parameters, "reasoning_effort") {
			epHasParam = true
		}
		if ep.Capabilities.ReasoningEffort == nil {
			continue
		}
		norm, _ := NormalizeEffortLevels(*ep.Capabilities.ReasoningEffort, "")
		if !epDeclared {
			epDeclared = true
			epCommon = norm
			continue
		}
		epCommon = slices.DeleteFunc(epCommon, func(level string) bool {
			return !slices.Contains(norm, level)
		})
	}
	switch {
	case epDeclared && len(epCommon) > 0:
		explicit = epCommon
	case epDeclared && len(epCommon) == 0 && len(explicit) == 0:
		explicitNone = true
	case m.Router.Capabilities.ReasoningEffort != nil:
		vals := *m.Router.Capabilities.ReasoningEffort
		if len(vals) > 0 && len(explicit) == 0 {
			explicit = vals
		} else if len(vals) == 0 && len(explicit) == 0 {
			explicitNone = true
		}
	}
	supportsReasoning = !explicitNone && (len(explicit) > 0 ||
		epHasParam ||
		m.Reasoning != nil ||
		slices.Contains(m.SupportedParameters, "reasoning") ||
		slices.Contains(m.SupportedParameters, "reasoning_effort"))
	return explicit, defaultEffort, explicitNone, supportsReasoning
}

func trustedRouterVerifiedEndpoints(m trustedRouterEntry) ([]trustedRouterEndpoint, []string) {
	var (
		verified []trustedRouterEndpoint
		hosts    []string
	)
	for _, ep := range m.Router.Endpoints {
		host := cmp.Or(ep.Slug, ep.Provider)
		if (ep.Tier != 3 && ep.Tier != 4) || host == "" {
			continue
		}
		// A model can offer tools through only some of its hosts.
		tools := slices.Contains(ep.Parameters, "tools")
		if ep.Capabilities.Tools != nil {
			tools = *ep.Capabilities.Tools
		}
		if !tools {
			continue
		}
		verified = append(verified, ep)
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return verified, hosts
}

func trustedRouterModelsWithEfforts(r io.Reader, effortIdx *LiveEffortIndex) ([]catwalk.Model, error) {
	var catalog struct {
		Data []trustedRouterEntry `json:"data"`
	}
	if err := json.NewDecoder(r).Decode(&catalog); err != nil {
		return nil, err
	}
	var models []catwalk.Model
	for _, m := range catalog.Data {
		if m.ID == "" || m.ContextLength <= 0 || !slices.Contains(m.SupportedParameters, "tools") {
			continue
		}
		verified, hosts := trustedRouterVerifiedEndpoints(m)
		if len(hosts) == 0 {
			continue
		}
		explicit, def, explicitNone, supports := trustedRouterReasoningMeta(m, verified)
		base := m.openRouterModel
		base.Reasoning = nil
		model := openRouterCatwalkModel(base)
		model.Reasoning = resolveDynamicReasoning(explicit, def, explicitNone, supports, !explicitNone, m.ID, model.Name, effortIdx)
		model.Options.ProviderOptions = map[string]any{"trustedrouter_hosts": hosts}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("TrustedRouter has no verified E2EE models with tool support")
	}
	return models, nil
}

// readTrustedRouterLiveEfforts fetches TrustedRouter's public model list and
// indexes each model's provider-reported effort metadata by lowercased ID.
func readTrustedRouterLiveEfforts(ctx context.Context, targetURL string) (map[string]LiveEffort, error) {
	var catalog struct {
		Data []trustedRouterEntry `json:"data"`
	}
	if err := getJSON(ctx, targetURL, &catalog); err != nil {
		return nil, err
	}
	efforts := make(map[string]LiveEffort, len(catalog.Data))
	for _, m := range catalog.Data {
		id := strings.ToLower(strings.TrimSpace(m.ID))
		if id == "" {
			continue
		}
		verified, _ := trustedRouterVerifiedEndpoints(m)
		explicit, def, explicitNone, supports := trustedRouterReasoningMeta(m, verified)
		levels, normDef := NormalizeEffortLevels(explicit, def)
		efforts[id] = LiveEffort{
			Levels:       levels,
			Default:      cmp.Or(normDef, strings.ToLower(strings.TrimSpace(def))),
			Thinking:     supports,
			ExplicitNone: explicitNone,
		}
	}
	return efforts, nil
}
