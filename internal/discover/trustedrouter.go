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

	"charm.land/catwalk/v3/pkg/catwalk"
)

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
	return trustedRouterModels(io.LimitReader(resp.Body, 32<<20))
}

func trustedRouterModels(r io.Reader) ([]catwalk.Model, error) {
	var catalog struct {
		Data []struct {
			openRouterModel
			Router struct {
				Endpoints []struct {
					Tier         int      `json:"privacy_tier"`
					Slug         string   `json:"provider_slug"`
					Provider     string   `json:"provider"`
					Parameters   []string `json:"supported_parameters"`
					Capabilities struct {
						Tools *bool `json:"tools"`
					} `json:"capabilities"`
				} `json:"endpoints"`
			} `json:"trustedrouter"`
		} `json:"data"`
	}
	if err := json.NewDecoder(r).Decode(&catalog); err != nil {
		return nil, err
	}
	var models []catwalk.Model
	for _, m := range catalog.Data {
		if m.ID == "" || m.ContextLength <= 0 || !slices.Contains(m.SupportedParameters, "tools") {
			continue
		}
		var hosts []string
		for _, ep := range m.Router.Endpoints {
			host := cmp.Or(ep.Slug, ep.Provider)
			if (ep.Tier != 3 && ep.Tier != 4) || host == "" || slices.Contains(hosts, host) {
				continue
			}
			// A model can offer tools through only some of its hosts.
			tools := slices.Contains(ep.Parameters, "tools")
			if ep.Capabilities.Tools != nil {
				tools = *ep.Capabilities.Tools
			}
			if tools {
				hosts = append(hosts, host)
			}
		}
		if len(hosts) == 0 {
			continue
		}
		slices.Sort(hosts)
		model := openRouterCatwalkModel(m.openRouterModel)
		model.Options.ProviderOptions = map[string]any{"trustedrouter_hosts": hosts}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("TrustedRouter has no verified E2EE models with tool support")
	}
	return models, nil
}
