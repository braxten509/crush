package cliagent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

// Every tool step of a running turn asks for its own fresh reading, so
// the meter moves every tool call: the store's idle refresh interval must
// not skip a reading another tool step just asked for.
func TestRefreshLimitsDuringTurnFetchesEveryCall(t *testing.T) {
	var fetches atomic.Int32
	restore := SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]Limit, error){
		config.TypeAGYCLI: func(context.Context) ([]Limit, error) {
			fetches.Add(1)
			return []Limit{{Name: "5h", Used: 42}}, nil
		},
	})
	defer restore()

	RefreshLimitsDuringTurn(context.Background(), config.TypeAGYCLI, "")
	// A tool step right behind the first gets its own reading too. The
	// pending guard shares one in-flight read, so keep asking until it
	// clears; under the idle interval the count would stay at one.
	require.Eventually(t, func() bool {
		RefreshLimitsDuringTurn(context.Background(), config.TypeAGYCLI, "")
		return fetches.Load() >= 2
	}, 5*time.Second, 50*time.Millisecond)
}

func TestCommandCodePublishesUsageDuringAndAfterReply(t *testing.T) {
	kind := config.TypeCommandCodeCLI
	var fetches, used atomic.Int32
	fetchStarted, finishFetch := make(chan struct{}), make(chan struct{})
	used.Store(17)
	t.Cleanup(SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]Limit, error){
		kind: func(context.Context) ([]Limit, error) {
			balance := float64(used.Load())
			if fetches.Add(1) == 2 {
				close(fetchStarted)
				select {
				case <-finishFetch:
				case <-t.Context().Done():
					return nil, context.Canceled
				}
			}
			return []Limit{{Name: "5h", Used: balance}}, nil
		},
	}))

	readings := make(chan float64, 2)
	t.Cleanup(SubscribeLimits(func(updatedKind catwalk.Type, account string) {
		if updatedKind == kind && account == "" {
			if windows := Limits(kind, ""); len(windows) != 0 {
				select {
				case readings <- windows[0].Used:
				case <-t.Context().Done():
				}
			}
		}
	}))
	wantUsage := func(want float64) {
		t.Helper()
		select {
		case got := <-readings:
			require.Equal(t, want, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("usage reading %g was not published", want)
		}
	}

	r := acpRun{
		ctx: t.Context(), name: "commandcode", m: &Model{Kind: kind},
		t:     Turn{Emit: func(Event) error { return nil }},
		calls: make(map[string]*acpTool), stopSteer: func() {},
	}
	toolStep := func(id string) {
		t.Helper()
		done, err, _ := r.handleLine("", rpcMessage{
			Method: "session/update",
			Params: []byte(`{"update":{"sessionUpdate":"tool_call","toolCallId":"` + id + `","title":"Read","status":"pending"}}`),
		})
		require.NoError(t, err)
		require.False(t, done)
	}
	toolStep("read")
	wantUsage(17)

	// Finish the turn while a tool-step reading is still in flight.
	used.Store(20)
	toolStep("read-next")
	select {
	case <-fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("second tool-step read did not start")
	}
	used.Store(23)
	done, err, _ := r.handleLine(acpPromptID, rpcMessage{
		Result: []byte(`{"stopReason":"end_turn"}`),
	})
	require.NoError(t, err)
	require.True(t, done)
	close(finishFetch)
	wantUsage(20)
	wantUsage(23)
}
