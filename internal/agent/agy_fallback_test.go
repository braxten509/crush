package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
	"github.com/stretchr/testify/require"
)

// An old full reading must not hide the last usable AGY login. The fake
// AGY peer accepts requests for the selected model regardless of prompt wording.
func TestAGYFallbackReachesFifthAccount(t *testing.T) {
	const model = "gemini-4-neon-xhigh"
	const kind = config.TypeAGYCLI
	ids := []string{"agy-2", "agy-3", "agy-4", "agy-5", ""}
	var blocks []config.FallbackBlock
	for _, id := range ids {
		blocks = append(blocks, useBlock(kind, id, model))
	}
	blocks[2].MoveAtPercent = 80
	c, sid := fallbackCoordinator(t, blocks, nil, nil)
	cfg := c.cfg.Config()
	cfg.Providers.Set(string(kind), config.ProviderConfig{ID: string(kind), Name: "AGY", Type: kind, Models: []catwalk.Model{{ID: model, Name: "Neon"}}})
	for _, id := range ids[:4] {
		cfg.Options.Accounts = append(cfg.Options.Accounts, config.Account{ID: id, Kind: kind})
	}
	cfg.Options.AccountOrder = map[string][]string{string(kind): ids}
	cfg.Options.Fallback.AccountsFirst = true
	limit := func(used float64) []cliagent.Limit {
		return []cliagent.Limit{{Name: "5h", Model: "Gemini 4 Neon", Used: used}}
	}
	t.Cleanup(cliagent.SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]cliagent.Limit, error){
		kind: func(ctx context.Context) ([]cliagent.Limit, error) {
			switch cliagent.LimitAccount(ctx) {
			case ids[1]:
				return nil, cliagent.ErrAGYSignedOut
			case ids[2]:
				return limit(85), nil
			default:
				return nil, errors.New("usage report timed out")
			}
		},
	}))
	c.markOut(fallback.Account{Kind: kind, ID: ids[3]}, model, errors.New("individual quota reached"), time.Now())
	cliagent.StoreAccountLimits(kind, ids[4], limit(100), -1)
	bin := filepath.Join(t.TempDir(), "agy")
	marker := filepath.Join(t.TempDir(), "model-checked")
	t.Setenv("EXPECTED_AGY_MODEL", model)
	t.Setenv("AGY_CHECK_MARKER", marker)
	const peer = `#!/usr/bin/env python3
import json, os, sys
selected = None
for line in sys.stdin:
    req = json.loads(line)
    method = req["method"]
    result = {}
    if method == "initialize":
        result = {"protocolVersion": 1}
    elif method == "session/new":
        result = {"sessionId": "fixture"}
    elif method == "session/set_model":
        selected = req["params"]["modelId"]
    elif method == "session/prompt":
        if selected != os.environ["EXPECTED_AGY_MODEL"]:
            sys.exit(1)
        with open(os.environ["AGY_CHECK_MARKER"], "w") as f:
            f.write(selected)
        update = {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "OK"}}
        print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"update":update}}), flush=True)
        result = {"stopReason":"end_turn"}
    print(json.dumps({"jsonrpc":"2.0","id":req["id"],"result":result}), flush=True)
`
	require.NoError(t, os.WriteFile(bin, []byte(peer), 0o700))
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	c.fallback.try = nil // Use the normal model check against the fake AGY peer.
	resumed := make(chan string, 1)
	c.fallback.send = func(id string) { resumed <- id }
	require.True(t, c.handleAccountError(t.Context(), sid, fallbackModelOf(blocks[0]), errors.New("agy: Individual quota reached.")))
	select {
	case id := <-resumed:
		require.Equal(t, sid, id)
		require.Equal(t, fallbackModelOf(blocks[4]), chatModelOf(t, c, id))
		checked, err := os.ReadFile(marker)
		require.NoError(t, err)
		require.Equal(t, model, string(checked))
	case <-time.After(5 * time.Second):
		t.Fatal("the chat never resumed on the remaining account")
	}
}
