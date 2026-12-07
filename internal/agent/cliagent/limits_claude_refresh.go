package cliagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/charmbracelet/crush/internal/lock"
)

// claudeTokenURL is Anthropic's OAuth token endpoint (the one Claude Code
// uses to refresh an expired access token). Tests point it at a local server.
var claudeTokenURL = "https://platform.claude.com/v1/oauth/token"

// claudeOAuthClientID is Claude Code's public OAuth client ID.
const claudeOAuthClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"

// errNoClaudeRefreshToken indicates the credentials file has no OAuth refresh
// token, so callers fall back to Claude Code's CLI status command.
var errNoClaudeRefreshToken = errors.New("no claude refresh token")

type claudeTokenResponse struct {
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	Scope                 string `json:"scope"`
}

// renewClaudeLogin refreshes an expired or rejected Claude Code OAuth login.
// It exchanges the account's refresh token directly with Anthropic's OAuth
// token endpoint (because `claude auth status` inspects login state without
// rotating expired access tokens), falling back to `claude auth status` only
// when no refresh token is stored.
func renewClaudeLogin(ctx context.Context, dir, account, failedAccessToken string) (claudeCredentials, error) {
	creds, err := refreshClaudeOAuthToken(ctx, dir, failedAccessToken)
	if !errors.Is(err, errNoClaudeRefreshToken) {
		return creds, err
	}
	if err := refreshClaudeLogin(ctx, account); err != nil {
		return claudeCredentials{}, err
	}
	return readClaudeCredentials(dir)
}

// refreshClaudeOAuthToken acquires a per-account file lock, re-checks whether
// another process already refreshed the credentials, exchanges the OAuth
// refresh token, and atomically writes the updated credentials back to disk.
func refreshClaudeOAuthToken(ctx context.Context, dir, failedAccessToken string) (claudeCredentials, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return claudeCredentials{}, err
	}
	lockCtx, lockCancel := context.WithTimeout(ctx, 20*time.Second)
	unlock, err := lock.File(lockCtx, filepath.Join(dir, ".credentials.json.lock"))
	lockCancel()
	if err != nil {
		return claudeCredentials{}, err
	}
	defer unlock()

	creds, err := readClaudeCredentials(dir)
	if err != nil {
		return claudeCredentials{}, err
	}
	// Another engine or Claude Code process may have renewed the token while
	// we waited for the lock; reuse it rather than replaying a rotated token.
	if !claudeLoginExpired(creds) && (failedAccessToken == "" || creds.OAuth.AccessToken != failedAccessToken) {
		return creds, nil
	}
	if creds.OAuth.RefreshToken == "" {
		return claudeCredentials{}, errNoClaudeRefreshToken
	}

	tok, err := exchangeClaudeRefreshToken(ctx, creds.OAuth.RefreshToken, creds.OAuth.Scopes)
	if err != nil {
		return claudeCredentials{}, err
	}
	return writeRefreshedClaudeCredentials(dir, tok, time.Now().UnixMilli())
}

// exchangeClaudeRefreshToken posts a refresh_token grant to Anthropic's OAuth
// token endpoint in the same JSON shape Claude Code uses.
func exchangeClaudeRefreshToken(ctx context.Context, refreshToken string, scopes []string) (claudeTokenResponse, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	payload := map[string]any{
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
		"client_id":     claudeOAuthClientID,
	}
	if len(scopes) > 0 {
		payload["scope"] = strings.Join(scopes, " ")
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return claudeTokenResponse{}, err
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, claudeTokenURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return claudeTokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return claudeTokenResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		after, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return claudeTokenResponse{}, refusedError{
			msg:   fmt.Sprintf("%s: %s", claudeTokenURL, resp.Status),
			after: time.Duration(after) * time.Second,
		}
	}
	if resp.StatusCode != http.StatusOK {
		return claudeTokenResponse{}, formatOAuthRefreshError(claudeTokenURL, resp.Status, resp.Body)
	}

	var tok claudeTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return claudeTokenResponse{}, err
	}
	if tok.AccessToken == "" || tok.ExpiresIn <= 0 {
		return claudeTokenResponse{}, errors.New("claude token refresh returned incomplete token")
	}
	return tok, nil
}

func formatOAuthRefreshError(endpoint, status string, body io.Reader) error {
	raw, _ := io.ReadAll(io.LimitReader(body, 1024))
	var oauthErr struct {
		Err  string `json:"error"`
		Desc string `json:"error_description"`
	}
	if json.Unmarshal(raw, &oauthErr) == nil && (oauthErr.Err != "" || oauthErr.Desc != "") {
		detail := strings.TrimSpace(strings.TrimSpace(oauthErr.Err) + " " + strings.TrimSpace(oauthErr.Desc))
		return fmt.Errorf("%s: %s (%s)", endpoint, status, detail)
	}
	return fmt.Errorf("%s: %s", endpoint, status)
}

// writeRefreshedClaudeCredentials updates only the refreshed OAuth fields in
// .credentials.json, preserving all other top-level and claudeAiOauth keys,
// and swaps the file atomically with 0600 permissions.
func writeRefreshedClaudeCredentials(dir string, tok claudeTokenResponse, nowMs int64) (claudeCredentials, error) {
	path := filepath.Join(dir, ".credentials.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return claudeCredentials{}, err
	}

	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &root); err != nil {
		return claudeCredentials{}, err
	}
	oauth := map[string]any{}
	if existing, ok := root["claudeAiOauth"]; ok && len(existing) > 0 {
		if err := json.Unmarshal(existing, &oauth); err != nil {
			return claudeCredentials{}, err
		}
	}

	oauth["accessToken"] = tok.AccessToken
	oauth["expiresAt"] = nowMs + tok.ExpiresIn*1000
	if tok.RefreshToken != "" {
		oauth["refreshToken"] = tok.RefreshToken
	}
	if tok.RefreshTokenExpiresIn > 0 {
		oauth["refreshTokenExpiresAt"] = nowMs + tok.RefreshTokenExpiresIn*1000
	}
	if fields := strings.Fields(tok.Scope); len(fields) > 0 {
		oauth["scopes"] = fields
	}

	encodedOAuth, err := json.Marshal(oauth)
	if err != nil {
		return claudeCredentials{}, err
	}
	root["claudeAiOauth"] = encodedOAuth

	encodedRoot, err := json.Marshal(root)
	if err != nil {
		return claudeCredentials{}, err
	}

	tmp := path + "." + uuid.NewString() + ".tmp"
	if err := os.WriteFile(tmp, encodedRoot, 0o600); err != nil {
		return claudeCredentials{}, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return claudeCredentials{}, err
	}

	var updated claudeCredentials
	if err := json.Unmarshal(encodedRoot, &updated); err != nil {
		return claudeCredentials{}, err
	}
	return updated, nil
}
