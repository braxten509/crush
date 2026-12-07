package cliagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/stretchr/testify/require"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/lock"
)

// claudeFakeHome gives the account an expired login and a `claude` script
// that writes a fresh one, so the usage read can run without a real login.
func claudeFakeHome(t *testing.T, script string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"old","expiresAt":1}}`), 0o600))
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"+script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestClaudeExpiredLoginIsRefreshedBeforeUsage: an expired account is looked
// at again through Claude Code's own status command, which renews the login
// without a browser or a model request, then the usage address is read.
func TestClaudeExpiredLoginIsRefreshedBeforeUsage(t *testing.T) {
	claudeFakeHome(t, `cat > "$HOME/.claude/.credentials.json" <<'EOF'
{"claudeAiOauth":{"accessToken":"fresh","expiresAt":4102444800000}}
EOF
`)
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":12,"resets_at":"2026-10-24T18:00:00Z"}}`))
	}))
	t.Cleanup(server.Close)
	saved := claudeUsageURL
	claudeUsageURL = server.URL
	t.Cleanup(func() { claudeUsageURL = saved })

	limits, err := fetchClaudeLimits(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Bearer fresh", gotAuth)
	require.Len(t, limits, 1)
	require.Equal(t, "5h", limits[0].Name)
	require.InDelta(t, 12, limits[0].Used, 0.001)
}

func TestClaudeExpiredLoginStaysUnreadWhenRefreshFails(t *testing.T) {
	claudeFakeHome(t, "exit 1\n")
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	t.Cleanup(server.Close)
	saved := claudeUsageURL
	claudeUsageURL = server.URL
	t.Cleanup(func() { claudeUsageURL = saved })

	_, err := fetchClaudeLimits(t.Context())
	require.Error(t, err)
	require.Zero(t, hits)
}

// Anthropic's usage answer lists a model family's own limit apart from the
// account's (a weekly one for Fable; owner, 2026-11-12): it shows on that
// family's chats only, and a turn's own update, which carries only the
// account's windows, does not take it away.
func TestClaudeModelLimitShowsOnItsModelAndOutlastsATurn(t *testing.T) {
	claudeFakeHome(t, "exit 1\n")
	home, _ := os.UserHomeDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"fresh","expiresAt":4102444800000}}`), 0o600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":12,"resets_at":"2099-01-01T00:00:00Z"},"seven_day":{"utilization":39,"resets_at":"2099-01-01T00:00:00Z"},"limits":[
{"kind":"session","group":"session","percent":12,"resets_at":"2099-01-01T00:00:00Z","scope":null},
{"kind":"weekly_all","group":"weekly","percent":39,"resets_at":"2099-01-01T00:00:00Z","scope":null},
{"kind":"weekly_scoped","group":"weekly","percent":43,"resets_at":"2099-01-01T00:00:00Z","scope":{"model":{"id":null,"display_name":"Fable"},"surface":null}}]}`))
	}))
	t.Cleanup(server.Close)
	saved := claudeUsageURL
	claudeUsageURL = server.URL
	t.Cleanup(func() { claudeUsageURL = saved })

	limits, err := fetchClaudeLimits(t.Context())
	require.NoError(t, err)
	key := limitKey{config.TypeClaudeCode, "fable-test"}
	setLimits(key, limits, -1)
	names := func(model string) []string {
		var out []string
		for _, l := range AccountLimits(key.kind, key.account, model) {
			out = append(out, fmt.Sprintf("%s %.0f", l.Name, l.Used))
		}
		return out
	}
	require.Equal(t, []string{"5h 12", "Weekly 39", "Weekly Fable 43"}, names("fable"))
	require.Equal(t, []string{"5h 12", "Weekly 39"}, names("opus"))

	turn := claudeRateLimit([]byte(`{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.2,"resetsAt":4102444800},"seven_day":{"utilization":0.4,"resetsAt":4102444800}}}}`))
	setLimits(key, mergeTurnLimits(key, turn), -1)
	require.Equal(t, []string{"5h 20", "Weekly 40", "Weekly Fable 43"}, names("fable"))
}

// A working Claude chat asks for its whole usage reading itself, since the
// apps' timers wait while it works, but only once every few minutes.
func TestClaudeTurnAsksForUsageOnlyOnceInAWhile(t *testing.T) {
	var asked atomic.Int32
	defer SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]Limit, error){
		config.TypeClaudeCode: func(context.Context) ([]Limit, error) {
			asked.Add(1)
			return []Limit{{Name: "Weekly Fable", Used: 43, Model: "Fable"}}, nil
		},
	})()
	key := limitKey{config.TypeClaudeCode, "turn-usage-test"}
	refreshUsageDuringTurn(t.Context(), key)
	require.Eventually(t, func() bool { return len(AccountLimits(key.kind, key.account, "fable")) == 1 }, time.Second, 5*time.Millisecond)
	refreshUsageDuringTurn(t.Context(), key)
	require.Never(t, func() bool { return asked.Load() > 1 }, 200*time.Millisecond, 20*time.Millisecond)
}

func TestClaudeExpiredLoginRefreshesViaOAuthTokenEndpoint(t *testing.T) {
	// Fake claude exits 1 so this proves the OAuth token endpoint is used
	// directly instead of `claude auth status`.
	claudeFakeHome(t, "exit 1\n")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	credPath := filepath.Join(home, ".claude", ".credentials.json")
	initial := `{
		"claudeAiOauth": {
			"accessToken": "old-access",
			"refreshToken": "old-refresh",
			"expiresAt": 1,
			"scopes": ["user:inference", "user:profile"],
			"subscriptionType": "pro",
			"accountUuid": "acct-123"
		},
		"mcpOAuth": {"srv": {"token": "keep"}}
	}`
	require.NoError(t, os.WriteFile(credPath, []byte(initial), 0o600))

	var gotReq map[string]any
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600,"refresh_token_expires_in":86400,"scope":"user:inference user:profile"}`))
	}))
	t.Cleanup(tokenServer.Close)
	savedTokenURL := claudeTokenURL
	claudeTokenURL = tokenServer.URL
	t.Cleanup(func() { claudeTokenURL = savedTokenURL })

	var gotAuth string
	usageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":7,"resets_at":"2099-01-01T00:00:00Z"},"seven_day":{"utilization":36,"resets_at":"2099-01-04T00:00:00Z"}}`))
	}))
	t.Cleanup(usageServer.Close)
	savedUsageURL := claudeUsageURL
	claudeUsageURL = usageServer.URL
	t.Cleanup(func() { claudeUsageURL = savedUsageURL })

	limits, err := fetchClaudeLimits(t.Context())
	require.NoError(t, err)
	require.Equal(t, "refresh_token", gotReq["grant_type"])
	require.Equal(t, "old-refresh", gotReq["refresh_token"])
	require.Equal(t, claudeOAuthClientID, gotReq["client_id"])
	require.Equal(t, "user:inference user:profile", gotReq["scope"])
	require.Equal(t, "Bearer new-access", gotAuth)
	require.Len(t, limits, 2)
	require.InDelta(t, 7, limits[0].Used, 0.001)
	require.InDelta(t, 36, limits[1].Used, 0.001)

	// Updated credentials must persist rotated tokens while preserving
	// unrelated fields and 0600 permissions.
	info, err := os.Stat(credPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	raw, err := os.ReadFile(credPath)
	require.NoError(t, err)
	var saved map[string]any
	require.NoError(t, json.Unmarshal(raw, &saved))
	require.Contains(t, saved, "mcpOAuth")
	oauth, ok := saved["claudeAiOauth"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "new-access", oauth["accessToken"])
	require.Equal(t, "new-refresh", oauth["refreshToken"])
	require.Equal(t, "pro", oauth["subscriptionType"])
	require.Equal(t, "acct-123", oauth["accountUuid"])
	require.Greater(t, oauth["expiresAt"].(float64), float64(time.Now().UnixMilli()))
	require.Greater(t, oauth["refreshTokenExpiresAt"].(float64), float64(time.Now().UnixMilli()))
}

func TestClaudeUsage401RefreshesAndRetriesOnce(t *testing.T) {
	claudeFakeHome(t, "exit 1\n")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	credPath := filepath.Join(home, ".claude", ".credentials.json")
	require.NoError(t, os.WriteFile(credPath, []byte(`{"claudeAiOauth":{"accessToken":"stale-valid-ts","refreshToken":"rt-1","expiresAt":4102444800000}}`), 0o600))

	var tokenHits atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenHits.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"fresh-after-401","refresh_token":"rt-2","expires_in":3600}`))
	}))
	t.Cleanup(tokenServer.Close)
	savedTokenURL := claudeTokenURL
	claudeTokenURL = tokenServer.URL
	t.Cleanup(func() { claudeTokenURL = savedTokenURL })

	var auths []string
	usageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer fresh-after-401" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":15,"resets_at":"2099-01-01T00:00:00Z"}}`))
	}))
	t.Cleanup(usageServer.Close)
	savedUsageURL := claudeUsageURL
	claudeUsageURL = usageServer.URL
	t.Cleanup(func() { claudeUsageURL = savedUsageURL })

	limits, err := fetchClaudeLimits(t.Context())
	require.NoError(t, err)
	require.Equal(t, int32(1), tokenHits.Load())
	require.Equal(t, []string{"Bearer stale-valid-ts", "Bearer fresh-after-401"}, auths)
	require.Len(t, limits, 1)
	require.InDelta(t, 15, limits[0].Used, 0.001)
}

func TestClaudeRefreshDoubleCheckedLockSkipsDuplicateRequest(t *testing.T) {
	claudeFakeHome(t, "exit 1\n")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	dir := filepath.Join(home, ".claude")
	credPath := filepath.Join(dir, ".credentials.json")
	require.NoError(t, os.WriteFile(credPath, []byte(`{"claudeAiOauth":{"accessToken":"expired","refreshToken":"rt-1","expiresAt":1}}`), 0o600))

	var tokenHits atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenHits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(tokenServer.Close)
	savedTokenURL := claudeTokenURL
	claudeTokenURL = tokenServer.URL
	t.Cleanup(func() { claudeTokenURL = savedTokenURL })

	var gotAuth string
	usageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":4,"resets_at":"2099-01-01T00:00:00Z"}}`))
	}))
	t.Cleanup(usageServer.Close)
	savedUsageURL := claudeUsageURL
	claudeUsageURL = usageServer.URL
	t.Cleanup(func() { claudeUsageURL = savedUsageURL })

	// Hold the credentials lock while simulating another engine writing a
	// fresh token before releasing it.
	unlock, err := lock.File(t.Context(), filepath.Join(dir, ".credentials.json.lock"))
	require.NoError(t, err)
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.WriteFile(credPath, []byte(`{"claudeAiOauth":{"accessToken":"peer-refreshed","refreshToken":"rt-peer","expiresAt":4102444800000}}`), 0o600)
		unlock()
	}()

	limits, err := fetchClaudeLimits(t.Context())
	require.NoError(t, err)
	require.Zero(t, tokenHits.Load())
	require.Equal(t, "Bearer peer-refreshed", gotAuth)
	require.Len(t, limits, 1)
}

func TestClaudeRefreshTokenFailureReturnsErrorWithoutHittingUsage(t *testing.T) {
	claudeFakeHome(t, "exit 0\n")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	credPath := filepath.Join(home, ".claude", ".credentials.json")
	require.NoError(t, os.WriteFile(credPath, []byte(`{"claudeAiOauth":{"accessToken":"expired","refreshToken":"revoked-rt","expiresAt":1}}`), 0o600))

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Refresh token revoked"}`))
	}))
	t.Cleanup(tokenServer.Close)
	savedTokenURL := claudeTokenURL
	claudeTokenURL = tokenServer.URL
	t.Cleanup(func() { claudeTokenURL = savedTokenURL })

	var usageHits atomic.Int32
	usageServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		usageHits.Add(1)
	}))
	t.Cleanup(usageServer.Close)
	savedUsageURL := claudeUsageURL
	claudeUsageURL = usageServer.URL
	t.Cleanup(func() { claudeUsageURL = savedUsageURL })

	_, err = fetchClaudeLimits(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid_grant")
	require.Zero(t, usageHits.Load())
}
