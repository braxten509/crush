package config

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/csync"
	"github.com/stretchr/testify/require"
)

// When no cache exists yet (first launch), the refresh runs inline before
// the load returns; when a non-empty cache is already on disk, startup uses
// it immediately and refreshes in the background without blocking.
func TestStaleModelListRefreshesInBackgroundWhenCached(t *testing.T) {
	isolateModelCache(t)
	isolateModelRefresh(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(cliModelCachePath()), 0o700))
	require.NoError(t, os.WriteFile(cliModelCachePath(), []byte(`{"codex-cli":[{"id":"old","name":"Old"}]}`), 0o600))
	stale := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(cliModelCachePath(), stale, stale))

	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	refreshCLIModelList = func(string) {
		close(started)
		<-release
	}
	start := time.Now()
	maybeRefreshCLIModels("")
	require.Less(t, time.Since(start), 500*time.Millisecond, "a cached list must not block startup")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("expected background refresh to start")
	}
}

func TestMissingModelListIsReadBeforeTheLoadReturns(t *testing.T) {
	isolateModelCache(t)
	isolateModelRefresh(t)
	var refreshed atomic.Bool
	refreshCLIModelList = func(string) {
		time.Sleep(20 * time.Millisecond)
		refreshed.Store(true)
	}
	maybeRefreshCLIModels("")
	require.True(t, refreshed.Load(), "a missing list is read before the load goes on")
}

func TestFreshModelListIsNotReadAgain(t *testing.T) {
	isolateModelCache(t)
	isolateModelRefresh(t)
	writeModelCache(t, 0)
	var calls atomic.Int32
	refreshCLIModelList = func(string) { calls.Add(1) }
	maybeRefreshCLIModels("")
	require.Zero(t, calls.Load(), "a list younger than the TTL is already current")
}

// A CLI that hangs must not hold the app's start: the load goes on with the
// list it has and the refresh finishes on its own.
func TestSlowModelRefreshDoesNotHoldTheLoad(t *testing.T) {
	isolateModelCache(t)
	isolateModelRefresh(t)
	writeModelCache(t, 2*time.Hour)
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	refreshCLIModelList = func(string) { <-block }
	wait := modelRefreshWait
	modelRefreshWait = 20 * time.Millisecond
	t.Cleanup(func() { modelRefreshWait = wait })

	start := time.Now()
	maybeRefreshCLIModels("")
	require.Less(t, time.Since(start), 2*time.Second, "the refresh wait is capped")
}

// An engine reloads when its config files change, so a list refreshed in
// the background must read as one: that is how an open app gets the new
// levels without a restart.
func TestRefreshedModelListReadsAsAConfigChange(t *testing.T) {
	isolateModelCache(t)
	writeModelCache(t, 2*time.Hour)
	store, err := Load(t.Context(), t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)
	require.False(t, store.ConfigStaleness().Dirty)

	require.NoError(t, os.WriteFile(cliModelCachePath(), []byte(`{"refreshed":true}`), 0o600))
	require.True(t, store.ChangedOnDisk(), "a refreshed model list is a config change")
}

// When no cache exists yet, providers read the list the refresh just wrote.
func TestProvidersAreReadFromTheRefreshedList(t *testing.T) {
	isolateModelCache(t)
	isolateModelRefresh(t)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), nil, 0o700))
	refreshCLIModelList = func(string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(cliModelCachePath()), 0o700))
		fresh := `{"codex-cli":[{"id":"fresh-model","name":"Fresh","reasoning":{"thinking":"toggleable","effort_levels":[{"value":"low","display":"Low"},{"value":"high","display":"High"}]}}]}`
		require.NoError(t, os.WriteFile(cliModelCachePath(), []byte(fresh), 0o600))
	}
	detect, refresh := detectCLIs, refreshModels
	detectCLIs, refreshModels = true, true
	t.Cleanup(func() { detectCLIs, refreshModels = detect, refresh })

	cfg := &Config{Providers: csync.NewMapFrom(map[string]ProviderConfig{})}
	cfg.addCLIProviders(dir)

	codex, ok := cfg.Providers.Get(string(TypeCodexCLI))
	require.True(t, ok)
	require.Len(t, codex.Models, 1)
	require.Equal(t, "fresh-model", codex.Models[0].ID)
	require.Equal(t, []string{"low", "high"}, codex.Models[0].ReasoningEffortLevels())
}

// writeModelCache writes an empty model cache aged by age.
func writeModelCache(t *testing.T, age time.Duration) {
	t.Helper()
	file := cliModelCachePath()
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, []byte(`{}`), 0o600))
	at := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(file, at, at))
}

// isolateModelRefresh leaves the process-wide refresh as it was.
func isolateModelRefresh(t *testing.T) {
	t.Helper()
	refreshOnce = sync.Once{}
	refresh := refreshCLIModelList
	t.Cleanup(func() {
		refreshOnce = sync.Once{}
		refreshCLIModelList = refresh
	})
}
