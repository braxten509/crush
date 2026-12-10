package config

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/stretchr/testify/require"
)

func TestCommandCodeTierFilterMatchesSubscriptionPlan(t *testing.T) {
	catalogJSON := []byte(`{
		"data": [
			{"id": "deepseek/deepseek-v4.1-flash", "category": "opensource", "minimumPlan": "individual-go"},
			{"id": "claude-sonnet-5-5", "category": "opensource", "minimumPlan": "individual-goat"},
			{"id": "gpt-6.2-sol", "category": "premium", "minimumPlan": "individual-pro"},
			{"id": "claude-opus-5-5", "category": "premium", "minimumPlan": "individual-provider"},
			{"id": "locked-preview", "category": "premium", "minimumPlan": null},
			{"id": "category-only-premium", "category": "premium"}
		]
	}`)
	catalog, err := parseCommandCodeCatalogAccess(catalogJSON)
	require.NoError(t, err)

	all := []catwalk.Model{
		{ID: "deepseek/deepseek-v4.1-flash"},
		{ID: "claude-sonnet-5-5"},
		{ID: "gpt-6.2-sol"},
		{ID: "claude-opus-5-5"},
		{ID: "locked-preview"},
		{ID: "category-only-premium"},
		{ID: "byok/my-local-model"},
	}

	filterFor := func(planID string) []string {
		var ids []string
		for _, m := range all {
			meta, ok := lookupCommandCodeAccess(catalog, m.ID)
			if !ok || commandCodeModelAllowed(planID, meta) {
				ids = append(ids, m.ID)
			}
		}
		return ids
	}

	for _, goPlan := range []string{"individual-go", "individual-go-v1"} {
		require.Equal(t, []string{
			"deepseek/deepseek-v4.1-flash",
			"byok/my-local-model",
		}, filterFor(goPlan), goPlan)
	}

	// Unknown future plans fall back to showing every model.
	require.Len(t, filterFor("individual-future"), len(all))

	require.Equal(t, []string{
		"deepseek/deepseek-v4.1-flash",
		"claude-sonnet-5-5",
		"byok/my-local-model",
	}, filterFor("individual-goat"))

	require.Equal(t, []string{
		"deepseek/deepseek-v4.1-flash",
		"claude-sonnet-5-5",
		"gpt-6.2-sol",
		"category-only-premium",
		"byok/my-local-model",
	}, filterFor("individual-pro"))
}

func TestCommandCodeTierFilterIgnoresExtraCredits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("COMMAND_CODE_API_KEY", "")
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".commandcode"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".commandcode", "auth.json"), []byte(`{"apiKey":"test-key"}`), 0o600))

	var gotOrgID, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/whoami":
			_, _ = w.Write([]byte(`{"org":{"id":"org-1"}}`))
		case "/v1/billing/subscriptions":
			gotOrgID = r.URL.Query().Get("orgId")
			gotAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"active","planId":"individual-go"}}`))
		case "/v1/billing/credits":
			_, _ = w.Write([]byte(`{"credits":{"purchasedCredits":25,"freeCredits":5}}`))
		case "/provider/v1/models":
			_, _ = w.Write([]byte(`{"data":[
				{"id":"deepseek/deepseek-v4.1-flash","category":"opensource","minimumPlan":"individual-go"},
				{"id":"claude-sonnet-5-5","category":"opensource","minimumPlan":"individual-goat"},
				{"id":"gpt-6-astra","category":"premium","minimumPlan":"individual-provider"}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	prevAPI := commandCodeAPIBase
	commandCodeAPIBase = srv.URL
	t.Cleanup(func() { commandCodeAPIBase = prevAPI })

	in := []catwalk.Model{
		{ID: "deepseek/deepseek-v4.1-flash"},
		{ID: "claude-sonnet-5-5"},
		{ID: "gpt-6-astra"},
	}
	got := filterCommandCodeModelsByPlan(t.Context(), in)
	require.Equal(t, "org-1", gotOrgID)
	require.Equal(t, "Bearer test-key", gotAuth)
	require.Equal(t, []catwalk.Model{{ID: "deepseek/deepseek-v4.1-flash"}}, got)
}

func TestCommandCodeTierFilterKeepsAllWhenSignedOutOrUnavailable(t *testing.T) {
	in := []catwalk.Model{
		{ID: "deepseek/deepseek-v4.1-flash"},
		{ID: "claude-sonnet-5-5"},
	}

	// Signed out: keeps every model without hitting the network.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("COMMAND_CODE_API_KEY", "")
	require.Equal(t, in, filterCommandCodeModelsByPlan(t.Context(), in))

	// Signed in, server fails and no local cache exists: keeps every model.
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".commandcode"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".commandcode", "auth.json"), []byte(`{"apiKey":"test-key"}`), 0o600))

	subStatus := http.StatusInternalServerError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/whoami":
			if subStatus != http.StatusOK {
				http.Error(w, "down", subStatus)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		case "/v1/billing/subscriptions":
			if subStatus != http.StatusOK {
				http.Error(w, "down", subStatus)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"active","planId":"individual-go"}}`))
		default:
			http.Error(w, "down", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	prevAPI := commandCodeAPIBase
	commandCodeAPIBase = srv.URL
	t.Cleanup(func() { commandCodeAPIBase = prevAPI })

	require.Equal(t, in, filterCommandCodeModelsByPlan(t.Context(), in))

	// Signed in, subscription works, live catalog fails, local CLI cache exists:
	// falls back to the local cache and still filters by plan.
	subStatus = http.StatusOK
	cacheDir := filepath.Join(home, ".commandcode", "cache", "model-catalog", "v1")
	require.NoError(t, os.MkdirAll(cacheDir, 0o700))
	cached := `{"body":{"data":[
		{"id":"deepseek/deepseek-v4.1-flash","category":"opensource","minimumPlan":"individual-go"},
		{"id":"claude-sonnet-5-5","category":"opensource","minimumPlan":"individual-goat"}
	]}}`
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "catalog-test.json"), []byte(cached), 0o600))

	require.Equal(t, []catwalk.Model{{ID: "deepseek/deepseek-v4.1-flash"}}, filterCommandCodeModelsByPlan(t.Context(), in))
}
