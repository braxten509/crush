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
