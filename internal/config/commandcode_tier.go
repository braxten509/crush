package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
)

// commandCodeAPIBase is Command Code's API host for billing and client
// catalog lookups. Tests replace it.
var commandCodeAPIBase = "https://api.commandcode.ai"

// commandCodePlanOrder ranks Command Code subscription plans from lowest to
// highest, matching the Command Code CLI's own access rules.
var commandCodePlanOrder = []string{
	"individual-go",
	"individual-go-v1",
	"individual-goat",
	"individual-pro",
	"individual-pro-v1",
	"individual-provider",
	"individual-max",
	"individual-ultra",
	"teams-pro",
}

// commandCodeProRank is the lowest plan rank that includes "premium"
// category models when a catalog entry omits minimumPlan.
var commandCodeProRank = slices.Index(commandCodePlanOrder, "individual-pro")

type commandCodeCatalogAccess struct {
	Category        string
	MinimumPlan     string
	MinimumPlanNull bool
}

// filterCommandCodeModelsByPlan keeps only the models included in the user's
// active Command Code subscription plan, ignoring extra or free credits so
// higher-tier models are never picked by mistake. When the user is signed
// out, offline, or the plan cannot be determined, models are returned
// unchanged so the list never turns empty.
func filterCommandCodeModelsByPlan(ctx context.Context, models []catwalk.Model) []catwalk.Model {
	if len(models) == 0 {
		return models
	}
	key, err := commandCodeCLIKey()
	if err != nil {
		return models
	}
	planID, err := fetchCommandCodePlan(ctx, key)
	if err != nil {
		slog.Debug("Command Code plan lookup failed; keeping full model list", "error", err)
		return models
	}
	if _, known := commandCodePlanRank(planID); !known {
		return models
	}
	catalog, err := fetchCommandCodeCatalogAccess(ctx)
	if err != nil || len(catalog) == 0 {
		slog.Debug("Command Code catalog access lookup failed; keeping full model list", "error", err)
		return models
	}
	filtered := make([]catwalk.Model, 0, len(models))
	for _, m := range models {
		meta, ok := lookupCommandCodeAccess(catalog, m.ID)
		if !ok || commandCodeModelAllowed(planID, meta) {
			filtered = append(filtered, m)
		}
	}
	if len(filtered) == 0 {
		return models
	}
	return filtered
}

func lookupCommandCodeAccess(catalog map[string]commandCodeCatalogAccess, id string) (commandCodeCatalogAccess, bool) {
	if meta, ok := catalog[id]; ok {
		return meta, true
	}
	meta, ok := catalog[strings.ToLower(id)]
	return meta, ok
}

// commandCodePlanRank returns the tier rank for planID using exact names
// (case-insensitive, with underscores normalized to hyphens), matching the
// Command Code CLI so unknown future plans do not hide models.
func commandCodePlanRank(planID string) (int, bool) {
	id := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(planID)), "_", "-")
	if id == "" {
		return -1, false
	}
	i := slices.Index(commandCodePlanOrder, id)
	return i, i >= 0
}

// commandCodeModelAllowed reports whether planID includes a model with the
// given catalog access metadata, mirroring the Command Code CLI's own
// minimumPlan and category rules.
func commandCodeModelAllowed(planID string, meta commandCodeCatalogAccess) bool {
	planRank, ok := commandCodePlanRank(planID)
	if !ok {
		return true
	}
	cat := strings.ToLower(strings.TrimSpace(meta.Category))
	if cat != "opensource" && cat != "premium" {
		return true
	}
	if meta.MinimumPlanNull {
		return false
	}
	if meta.MinimumPlan != "" {
		if minRank, known := commandCodePlanRank(meta.MinimumPlan); known {
			return planRank >= minRank
		}
	}
	if cat == "premium" {
		return planRank >= commandCodeProRank
	}
	return true
}

func commandCodeHomeDir() string {
	dir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, ".commandcode")
}

// commandCodeCLIKey reads the API key from COMMAND_CODE_API_KEY or the login
// saved by `commandcode login`. The key is never logged.
func commandCodeCLIKey() (string, error) {
	if key := strings.TrimSpace(os.Getenv("COMMAND_CODE_API_KEY")); key != "" {
		return key, nil
	}
	homeDir := commandCodeHomeDir()
	if homeDir == "" {
		return "", errors.New("Command Code home directory unavailable")
	}
	data, err := os.ReadFile(filepath.Join(homeDir, "auth.json"))
	if err != nil {
		return "", err
	}
	var auth struct {
		APIKey string `json:"apiKey"`
	}
	if err := json.Unmarshal(data, &auth); err != nil || auth.APIKey == "" {
		return "", errors.New("Command Code is not signed in")
	}
	return auth.APIKey, nil
}

func fetchCommandCodePlan(ctx context.Context, apiKey string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	headers := map[string]string{
		"Accept":        "application/json",
		"Authorization": "Bearer " + apiKey,
		"User-Agent":    "cli",
	}

	var orgID string
	var whoami struct {
		Org *struct {
			ID string `json:"id"`
		} `json:"org"`
	}
	whoamiBody, err := commandCodeHTTPGet(ctx, commandCodeAPIBase+"/v1/whoami", headers)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(whoamiBody, &whoami); err != nil {
		return "", err
	}
	if whoami.Org != nil {
		orgID = whoami.Org.ID
	}

	subURL := commandCodeAPIBase + "/v1/billing/subscriptions"
	if orgID != "" {
		subURL += "?orgId=" + url.QueryEscape(orgID)
	}
	body, err := commandCodeHTTPGet(ctx, subURL, headers)
	if err != nil {
		return "", err
	}
	var sub struct {
		Success bool `json:"success"`
		Data    *struct {
			Status string `json:"status"`
			PlanID string `json:"planId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &sub); err != nil {
		return "", err
	}
	if !sub.Success || sub.Data == nil {
		return "", nil
	}
	switch sub.Data.Status {
	case "active", "trialing", "past_due":
		return sub.Data.PlanID, nil
	default:
		return "", nil
	}
}

func fetchCommandCodeCatalogAccess(ctx context.Context) (map[string]commandCodeCatalogAccess, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	headers := map[string]string{
		"Accept":     "application/json",
		"User-Agent": "cli",
	}
	if body, err := commandCodeHTTPGet(reqCtx, commandCodeAPIBase+"/provider/v1/models?view=client", headers); err == nil {
		if access, parseErr := parseCommandCodeCatalogAccess(body); parseErr == nil && len(access) > 0 {
			return access, nil
		}
	}
	return readCachedCommandCodeCatalogAccess()
}

func readCachedCommandCodeCatalogAccess() (map[string]commandCodeCatalogAccess, error) {
	homeDir := commandCodeHomeDir()
	if homeDir == "" {
		return nil, errors.New("Command Code home directory unavailable")
	}
	dir := filepath.Join(homeDir, "cache", "model-catalog", "v1")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var newestPath string
	var newestTime time.Time
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		if newestPath == "" || info.ModTime().After(newestTime) {
			newestPath = filepath.Join(dir, entry.Name())
			newestTime = info.ModTime()
		}
	}
	if newestPath == "" {
		return nil, errors.New("no cached Command Code model catalog found")
	}
	raw, err := os.ReadFile(newestPath)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Body json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper.Body) == 0 {
		return nil, errors.New("invalid cached Command Code model catalog")
	}
	return parseCommandCodeCatalogAccess(wrapper.Body)
}

func parseCommandCodeCatalogAccess(body []byte) (map[string]commandCodeCatalogAccess, error) {
	var payload struct {
		Data []struct {
			ID          string          `json:"id"`
			Aliases     []string        `json:"aliases"`
			Category    string          `json:"category"`
			MinimumPlan json.RawMessage `json:"minimumPlan"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	out := make(map[string]commandCodeCatalogAccess, len(payload.Data)*2)
	for _, entry := range payload.Data {
		if entry.ID == "" {
			continue
		}
		meta := commandCodeCatalogAccess{Category: entry.Category}
		raw := bytes.TrimSpace(entry.MinimumPlan)
		if bytes.Equal(raw, []byte("null")) {
			meta.MinimumPlanNull = true
		} else if len(raw) > 0 {
			var plan string
			if json.Unmarshal(raw, &plan) == nil {
				meta.MinimumPlan = plan
			}
		}
		out[entry.ID] = meta
		if lower := strings.ToLower(entry.ID); lower != entry.ID {
			if _, exists := out[lower]; !exists {
				out[lower] = meta
			}
		}
		for _, alias := range entry.Aliases {
			if alias == "" {
				continue
			}
			if _, exists := out[alias]; !exists {
				out[alias] = meta
			}
			if lower := strings.ToLower(alias); lower != alias {
				if _, exists := out[lower]; !exists {
					out[lower] = meta
				}
			}
		}
	}
	return out, nil
}

func commandCodeHTTPGet(ctx context.Context, targetURL string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Command Code request %s: %s", targetURL, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}
