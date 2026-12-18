package discover

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/stretchr/testify/require"
)

// TestDynamicEffortResolution verifies that router catalogs pick per-model
// effort levels dynamically (provider list first, then explicit OpenRouter
// live efforts without gateway wildcards, else Low/Medium/High/Max for
// thinking models) while hiding "none", respecting explicit empty lists, and
// keeping non-thinking siblings free of effort levels.
func TestDynamicEffortResolution(t *testing.T) {
	openRouterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
		 {"id":"deepseek/deepseek-v4.1-flash-1017","name":"DeepSeek: DeepSeek V4.1 Flash 1017",
		  "supported_parameters":["tools","reasoning"],
		  "reasoning":{"supported_efforts":["max","high","low","none"],"default_effort":"high"}},
		 {"id":"moonshotai/kimi-k3.1-pro","name":"MoonshotAI: Kimi K3.1 Pro",
		  "supported_parameters":["tools","reasoning"],
		  "reasoning":{"supported_efforts":["max","high","low","none"],"default_effort":"max"}},
		 {"id":"amazon/ergo-1.0","name":"Amazon: Ergo 1.0",
		  "supported_parameters":["tools","reasoning"],
		  "reasoning":{"supported_efforts":null,"default_effort":"none"}}
		]}`))
	}))
	defer openRouterSrv.Close()

	prevURL := publicModelsURL
	publicModelsURL = openRouterSrv.URL
	publicEfforts.Lock()
	prevOnDemandURL, prevOnDemandIdx := publicEfforts.onDemandURL, publicEfforts.onDemandIdx
	publicEfforts.onDemandURL = ""
	publicEfforts.onDemandIdx = nil
	publicEfforts.Unlock()
	t.Cleanup(func() {
		publicModelsURL = prevURL
		publicEfforts.Lock()
		publicEfforts.onDemandURL, publicEfforts.onDemandIdx = prevOnDemandURL, prevOnDemandIdx
		publicEfforts.Unlock()
	})

	// OrcaRouter: explicit provider list wins, abliterated variants match
	// explicit OpenRouter live efforts, OpenRouter wildcard (supported_efforts:
	// null) is skipped in favor of backup Low/Medium/High/Max, and non-thinking
	// models stay empty.
	orcaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[
			 {"id":"custom/explicit","name":"Explicit","supported_parameters":["tools","reasoning"],
			  "reasoning":{"supported_efforts":["xhigh","low","none"],"default_effort":"xhigh"}},
			 {"id":"plain/chat","name":"Plain Chat","supported_parameters":["tools"]}
			]}`))
		case "/api/pricing":
			_, _ = w.Write([]byte(`{"data":[
			 {"model_name":"orca/orcacyber-flash-1.0","display_name":"OrcaCyber: DeepSeek V4.1 Flash Abliterated",
			  "context_length":1000000,"supported_parameters":["reasoning_effort","tools"]},
			 {"model_name":"orca/orcacyber-k3.1-pro","display_name":"OrcaCyber: Kimi K3.1 Pro Abliterated / Uncensored",
			  "context_length":262144,"supported_parameters":["reasoning_effort","tools"]},
			 {"model_name":"orca/orcacyber-ergo-1.0","display_name":"Amazon Ergo 1.0 Cyber Post-Trained",
			  "context_length":200000,"supported_parameters":["reasoning_effort","tools"]},
			 {"model_name":"orca/orcacyber-ultra-1.0","display_name":"OrcaCyber Ultra 1.0",
			  "context_length":200000,"supported_parameters":["reasoning_effort","tools"]}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer orcaSrv.Close()

	orcaModels, err := OrcaRouterCatalog(context.Background(), orcaSrv.URL+"/v1", "", nil, plainResolver{})
	require.NoError(t, err)
	byID := make(map[string]catwalk.Model, len(orcaModels))
	for _, m := range orcaModels {
		byID[m.ID] = m
	}
	require.Equal(t, []string{"low", "xhigh"}, byID["custom/explicit"].ReasoningEffortLevels())
	require.Equal(t, "xhigh", byID["custom/explicit"].Reasoning.DefaultEffortLevel)
	require.Empty(t, byID["plain/chat"].ReasoningEffortLevels())
	require.Equal(t, []string{"low", "high", "max"}, byID["orca/orcacyber-flash-1.0"].ReasoningEffortLevels())
	require.Equal(t, "high", byID["orca/orcacyber-flash-1.0"].Reasoning.DefaultEffortLevel)
	require.Equal(t, []string{"low", "high", "max"}, byID["orca/orcacyber-k3.1-pro"].ReasoningEffortLevels())
	require.Equal(t, "max", byID["orca/orcacyber-k3.1-pro"].Reasoning.DefaultEffortLevel)
	require.Equal(t, []string{"low", "medium", "high", "max"}, byID["orca/orcacyber-ergo-1.0"].ReasoningEffortLevels(), "OpenRouter wildcard does not leak minimal/xhigh onto other services")
	require.Equal(t, "medium", byID["orca/orcacyber-ergo-1.0"].Reasoning.DefaultEffortLevel)
	require.Equal(t, []string{"low", "medium", "high", "max"}, byID["orca/orcacyber-ultra-1.0"].ReasoningEffortLevels())

	// Obscurify: matches :thinking variants, keeps bare non-thinking sibling
	// empty, and gives backup to unknown :thinking models.
	obsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
		 {"id":"orca/orcacyber-flash-1.0","name":"OrcaCyber DeepSeek V4.1 Flash (OrcaRouter)"},
		 {"id":"orca/orcacyber-flash-1.0:thinking","name":"OrcaCyber DeepSeek V4.1 Flash Thinking (OrcaRouter)"},
		 {"id":"tee/deepseek-v4.1-flash-1017-uncensored:thinking","name":"DeepSeek V4.1 Flash 1017 Uncensored TEE (Thinking) (Phala)"},
		 {"id":"custom/mystery:thinking","name":"Mystery Model"}
		]}`))
	}))
	defer obsSrv.Close()

	obsModels, err := ObscurifyCatalog(context.Background(), obsSrv.URL, nil, plainResolver{})
	require.NoError(t, err)
	obsByID := make(map[string]catwalk.Model, len(obsModels))
	for _, m := range obsModels {
		obsByID[m.ID] = m
	}
	require.Empty(t, obsByID["orca/orcacyber-flash-1.0"].ReasoningEffortLevels(), "bare model with :thinking sibling stays non-thinking")
	require.Equal(t, []string{"low", "high", "max"}, obsByID["orca/orcacyber-flash-1.0:thinking"].ReasoningEffortLevels())
	require.Equal(t, []string{"low", "high", "max"}, obsByID["tee/deepseek-v4.1-flash-1017-uncensored:thinking"].ReasoningEffortLevels())
	require.Equal(t, []string{"low", "medium", "high", "max"}, obsByID["custom/mystery:thinking"].ReasoningEffortLevels())

	// TrustedRouter: intersects verified endpoints' capabilities.reasoning_effort,
	// honors explicit empty [], and uses explicit OpenRouter lookup when null.
	idx := cachedOrFetchOpenRouterEfforts(context.Background())
	trModels, err := trustedRouterModelsWithEfforts(strings.NewReader(`{"data":[
	 {"id":"dealignai/deepseek-v4.1-flash-1017-uncensored","context_length":1000000,"supported_parameters":["tools"],
	  "trustedrouter":{"endpoints":[{"provider_slug":"phala","privacy_tier":3,"supported_parameters":["tools"]}]}},
	 {"id":"vendor/intersected","context_length":100000,"supported_parameters":["tools"],
	  "trustedrouter":{"endpoints":[
	   {"provider_slug":"host-a","privacy_tier":3,"supported_parameters":["tools"],"capabilities":{"tools":true,"reasoning_effort":["none","low","high","max"]}},
	   {"provider_slug":"host-b","privacy_tier":3,"supported_parameters":["tools"],"capabilities":{"tools":true,"reasoning_effort":["low","max"]}}
	  ]}},
	 {"id":"deepseek/deepseek-v4.1-flash-1017","context_length":1000000,"supported_parameters":["tools"],
	  "trustedrouter":{"endpoints":[{"provider_slug":"phala","privacy_tier":3,"supported_parameters":["tools"],"capabilities":{"tools":true,"reasoning_effort":[]}}]}}
	]}`), idx)
	require.NoError(t, err)
	trByID := make(map[string]catwalk.Model, len(trModels))
	for _, m := range trModels {
		trByID[m.ID] = m
	}
	require.Equal(t, []string{"low", "high", "max"}, trByID["dealignai/deepseek-v4.1-flash-1017-uncensored"].ReasoningEffortLevels())
	require.Equal(t, []string{"low", "max"}, trByID["vendor/intersected"].ReasoningEffortLevels())
	require.Empty(t, trByID["deepseek/deepseek-v4.1-flash-1017"].ReasoningEffortLevels(), "explicit empty reasoning_effort must stay empty")
}
