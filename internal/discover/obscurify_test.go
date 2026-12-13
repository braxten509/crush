package discover

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestObscurifyCatalog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[
 {"id":"vendor/plain","available":false,"context_length":8192,"pricing":{"prompt":"0.0000006","completion":0.0000025,"input_cache_read":"0.0000001"}},
 {"id":"vendor/coder","supported_parameters":["tools"]}]}`))
	}))
	defer server.Close()
	models, err := ObscurifyCatalog(t.Context(), server.URL+"/v1", nil, plainResolver{})
	require.NoError(t, err)
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
		if m.ID == "vendor/plain" {
			require.EqualValues(t, 8192, m.ContextWindow)
			require.InDelta(t, 0.6, m.Pricing.Input, 1e-9)
			require.InDelta(t, 2.5, m.Pricing.Output, 1e-9)
			require.InDelta(t, 0.1, m.Pricing.CacheHit, 1e-9)
		}
	}
	require.ElementsMatch(t, []string{"vendor/plain", "vendor/coder"}, ids)
}
