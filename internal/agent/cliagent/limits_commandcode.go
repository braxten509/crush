package cliagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// commandCodeAPI is Command Code's server; its own /usage view reads the
// two billing addresses below. Tests replace it.
var commandCodeAPI = "https://api.commandcode.ai"

// commandCodePlanCredits is each Command Code plan's monthly credit pool,
// copied from the Command Code CLI (v1.96.0): the server reports only the
// credits left, so the monthly percent needs the pool size.
var commandCodePlanCredits = map[string]float64{
	"individual-go":       10,
	"individual-goat":     70,
	"individual-pro-v1":   80,
	"individual-pro":      30,
	"individual-provider": 15,
	"individual-max":      150,
	"individual-ultra":    300,
	"teams-pro":           40,
}

// fetchCommandCodeLimits reads the 5-hour, weekly and monthly use of the
// Command Code login in ~/.commandcode/auth.json, the same numbers the
// CLI's /usage view shows (owner, 2026-12-08). The key is never logged.
func fetchCommandCodeLimits(ctx context.Context) ([]Limit, error) {
	key, err := commandCodeKey()
	if err != nil {
		return nil, err
	}
	headers := map[string]string{"Authorization": "Bearer " + key, "User-Agent": "cli"}
	type window struct {
		Used    float64 `json:"used"`
		Cap     float64 `json:"cap"`
		ResetAt int64   `json:"resetAt"` // milliseconds
	}
	var credits struct {
		Credits *struct {
			Monthly   float64 `json:"monthlyCredits"`
			Purchased float64 `json:"purchasedCredits"`
			Free      float64 `json:"freeCredits"`
		} `json:"credits"`
		Windows *struct {
			FiveHour *window `json:"fiveHour"`
			Weekly   *window `json:"weekly"`
		} `json:"windowLimits"`
	}
	if err := getJSON(ctx, commandCodeAPI+"/v1/billing/credits", headers, &credits); err != nil {
		return nil, err
	}
	var limits []Limit
	if w := credits.Windows; w != nil {
		for _, it := range []struct {
			name string
			at   *window
		}{{"5h", w.FiveHour}, {"Weekly", w.Weekly}} {
			if it.at != nil && it.at.Cap > 0 {
				limits = append(limits, Limit{Name: it.name, Used: min(100, it.at.Used/it.at.Cap*100), ResetsAt: msTime(it.at.ResetAt)})
			}
		}
	}
	if c := credits.Credits; c != nil {
		var sub struct {
			Data *struct {
				Status    string    `json:"status"`
				PlanID    string    `json:"planId"`
				PeriodEnd time.Time `json:"currentPeriodEnd"`
			} `json:"data"`
		}
		// A failed read is an error, so the store keeps the last full
		// reading instead of saving one without the monthly window.
		if err := getJSON(ctx, commandCodeAPI+"/v1/billing/subscriptions", headers, &sub); err != nil {
			return nil, err
		}
		if sub.Data != nil && sub.Data.Status == "active" {
			if pool, ok := commandCodePlanPool(sub.Data.PlanID); ok {
				left := max(0, c.Monthly) + max(0, c.Purchased) + max(0, c.Free)
				total := max(pool, c.Monthly) + max(0, c.Purchased) + max(0, c.Free)
				limits = append(limits, Limit{Name: "Monthly", Used: min(100, max(0, (total-left)/total*100)), ResetsAt: sub.Data.PeriodEnd.UTC()})
			}
		}
	}
	if len(limits) == 0 {
		return nil, ErrNoUsageSource
	}
	return limits, nil
}

// commandCodePlanPool is a plan's monthly credits, matched like the CLI
// does: the longest known plan name the ID starts with ("individual-go-v1"
// is Go).
func commandCodePlanPool(planID string) (float64, bool) {
	id := strings.ReplaceAll(strings.ToLower(planID), "_", "-")
	best, pool := "", 0.0
	for name, credits := range commandCodePlanCredits {
		if strings.HasPrefix(id, name) && len(name) > len(best) {
			best, pool = name, credits
		}
	}
	return pool, best != "" && pool > 0
}

// commandCodeKey is the API key Command Code saved at login.
func commandCodeKey() (string, error) {
	data, err := os.ReadFile(filepath.Join(commandCodeHome(), "auth.json"))
	if err != nil {
		return "", errors.New("Command Code is not signed in") //nolint:staticcheck
	}
	var auth struct {
		APIKey string `json:"apiKey"`
	}
	if json.Unmarshal(data, &auth) != nil || auth.APIKey == "" {
		return "", errors.New("Command Code is not signed in") //nolint:staticcheck
	}
	return auth.APIKey, nil
}

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
