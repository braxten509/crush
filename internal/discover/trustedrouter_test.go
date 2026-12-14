package discover

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTrustedRouterCatalog(t *testing.T) {
	models, err := trustedRouterModels(strings.NewReader(`{"data":[
 {"id":"mixed","context_length":32000,"supported_parameters":["tools"],"trustedrouter":{"endpoints":[
 {"provider_slug":"weak","privacy_tier":2},{"provider_slug":"safe","privacy_tier":3},
 {"provider_slug":"unknown"},{"provider_slug":"no-tools","privacy_tier":3,"supported_parameters":["temperature"]}]}},
 {"id":"weak","context_length":32000,"supported_parameters":["tools"],"trustedrouter":{"endpoints":[{"provider_slug":"weak","privacy_tier":2}]}}
 ]}`))
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, "mixed", models[0].ID)
	require.ElementsMatch(t, []string{"safe"}, models[0].Options.ProviderOptions["trustedrouter_hosts"])
}
