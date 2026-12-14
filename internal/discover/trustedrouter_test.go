package discover

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTrustedRouterCatalog(t *testing.T) {
	models, err := trustedRouterModels(strings.NewReader(`{"data":[
 {"id":"mixed","context_length":32000,"supported_parameters":["tools"],"trustedrouter":{"endpoints":[
 {"provider_slug":"weak","privacy_tier":2,"supported_parameters":["tools"]},{"provider_slug":"safe","privacy_tier":3,"supported_parameters":["tools"]},
 {"provider":"verified","privacy_tier":4,"capabilities":{"tools":true}},
 {"provider":"unspecified","privacy_tier":3},{"provider":"disabled","privacy_tier":3,"supported_parameters":["tools"],"capabilities":{"tools":false}},
 {"provider_slug":"unknown","supported_parameters":["tools"]},{"provider":"maple","privacy_tier":3,"supported_parameters":["max_tokens"]}]}},
 {"id":"weak","context_length":32000,"supported_parameters":["tools"],"trustedrouter":{"endpoints":[{"provider_slug":"weak","privacy_tier":2,"supported_parameters":["tools"]}]}}
 ]}`))
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, "mixed", models[0].ID)
	require.ElementsMatch(t, []string{"safe", "verified"}, models[0].Options.ProviderOptions["trustedrouter_hosts"])
}
