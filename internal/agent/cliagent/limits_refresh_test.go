package cliagent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/stretchr/testify/require"
)

func TestExplicitUsageRefreshBypassesCacheAndKeepsLastGoodData(t *testing.T) {
	kind := catwalk.Type("test-usage-refresh")
	t.Cleanup(func() {
		delete(limitFetchers, kind)
		limitStore.Lock()
		defer limitStore.Unlock()
		delete(limitStore.byKind, limitKey{kind: kind})
		delete(limitStore.fetched, limitKey{kind: kind})
		delete(limitStore.pending, limitKey{kind: kind})
	})
	setLimits(limitKey{kind: kind}, []Limit{{Name: "5h", Used: 10}}, -1)
	calls := 0
	limitFetchers[kind] = func(context.Context) ([]Limit, error) {
		calls++
		return []Limit{{Name: "5h", Used: 20}}, nil
	}
	require.False(t, RefreshLimits(t.Context(), kind))
	require.Zero(t, calls)
	require.NoError(t, RefreshLimitsNow(t.Context(), kind))
	require.Equal(t, 1, calls)
	require.Equal(t, float64(20), Limits(kind, "")[0].Used)
	limitFetchers[kind] = func(context.Context) ([]Limit, error) { return nil, errors.New("offline") }
	require.ErrorContains(t, RefreshLimitsNow(t.Context(), kind), "offline")
	require.Equal(t, float64(20), Limits(kind, "")[0].Used)
	limitFetchers[kind] = func(context.Context) ([]Limit, error) { return nil, nil }
	require.Error(t, RefreshLimitsNow(t.Context(), kind))
	require.Equal(t, float64(20), Limits(kind, "")[0].Used)
	limitStore.Lock()
	limitStore.pending[limitKey{kind: kind}] = true
	limitStore.Unlock()
	calls = 0
	limitFetchers[kind] = func(context.Context) ([]Limit, error) {
		calls++
		return []Limit{{Name: "5h", Used: 30}}, nil
	}
	require.ErrorIs(t, RefreshLimitsNow(t.Context(), kind), errRefreshPending)
	require.Zero(t, calls, "a refresh already in progress is not started twice")
}

func TestReadAccountLimitsNowReusesInFlightRefresh(t *testing.T) {
	kind := catwalk.Type("test-read-limits-inflight")
	k := limitKey{kind: kind, account: "agy-3"}
	t.Cleanup(func() {
		delete(limitFetchers, kind)
		limitStore.Lock()
		defer limitStore.Unlock()
		delete(limitStore.byKind, k)
		delete(limitStore.fetched, k)
		delete(limitStore.readAt, k)
		delete(limitStore.lastErr, k)
		delete(limitStore.pending, k)
		delete(limitStore.modelsAt, k)
	})

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	limitFetchers[kind] = func(context.Context) ([]Limit, error) {
		calls.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return []Limit{{Name: "5h", Used: 15}}, nil
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := RefreshAccountLimits(t.Context(), kind, "agy-3", true)
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight refresh to start")
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- ReadAccountLimitsNow(t.Context(), kind, "agy-3")
	}()
	// Let ReadAccountLimitsNow hit errRefreshPending before releasing the first refresh.
	time.Sleep(50 * time.Millisecond)
	close(release)

	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	require.Equal(t, int32(1), calls.Load(), "ReadAccountLimitsNow must reuse the fresh in-flight reading instead of fetching twice")
	limits := AccountLimits(kind, "agy-3", "")
	require.Len(t, limits, 1)
	require.Equal(t, float64(15), limits[0].Used)
}
