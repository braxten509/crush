// TrustedRouter accounts use only the verified, encrypted routing pool.
package config

import (
	"net/url"
	"strings"

	"github.com/charmbracelet/crush/internal/config/providers"
)

const TrustedRouterURL = providers.TrustedRouterURL

func IsTrustedRouterProvider(pc ProviderConfig) bool {
	if isNumberedProviderID(pc.ID, "trustedrouter") {
		return true
	}
	u, err := url.Parse(pc.BaseURL)
	if err != nil {
		return false
	}
	host := "." + strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return strings.HasSuffix(host, ".trustedrouter.com") || strings.HasSuffix(host, ".nytokenexchange.com")
}

// UsesTrustedRouter recognizes renamed accounts as well as built-in IDs.
func (c *Config) UsesTrustedRouter(id string) bool {
	var pc ProviderConfig
	if c != nil && c.Providers != nil {
		pc, _ = c.Providers.Get(id)
	}
	pc.ID = id
	return IsTrustedRouterProvider(pc)
}
