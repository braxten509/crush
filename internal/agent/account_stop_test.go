package agent

import (
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestEvaluateAccountStopRule(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 23, 0, 0, 0, time.UTC)
	reset5h := now.Add(2 * time.Hour)
	resetWeek := now.Add(48 * time.Hour)
	limits := []cliagent.Limit{
		{Name: "5h", Used: 82, ResetsAt: reset5h},       // 18% left
		{Name: "Weekly", Used: 60, ResetsAt: resetWeek}, // 40% left
	}

	// Any mode blocks when 5h is at or below 20% even if Weekly is above 15%.
	anyRule := config.AccountStopRule{FiveHour: 20, Weekly: 15, Mode: config.AccountStopAny}
	blocked, reason, openAt := evaluateAccountStopRule(anyRule, limits, now)
	require.True(t, blocked)
	require.Contains(t, reason, "5-hour")
	require.Equal(t, reset5h, openAt)

	// All mode does not block when only 5h is below its floor and Weekly is still above.
	allRule := config.AccountStopRule{FiveHour: 20, Weekly: 15, Mode: config.AccountStopAll}
	blocked, _, _ = evaluateAccountStopRule(allRule, limits, now)
	require.False(t, blocked)

	// All mode blocks when every configured window is at or below its floor,
	// and opens at the earliest reset.
	bothLow := []cliagent.Limit{
		{Name: "5h", Used: 85, ResetsAt: reset5h},       // 15% left
		{Name: "Weekly", Used: 88, ResetsAt: resetWeek}, // 12% left
	}
	blocked, reason, openAt = evaluateAccountStopRule(allRule, bothLow, now)
	require.True(t, blocked)
	require.Contains(t, reason, "5-hour")
	require.Contains(t, reason, "Weekly")
	require.Equal(t, reset5h, openAt)

	// Expired windows count as 100% left and do not block.
	expired := []cliagent.Limit{
		{Name: "5h", Used: 95, ResetsAt: now.Add(-time.Minute)},
	}
	blocked, _, _ = evaluateAccountStopRule(anyRule, expired, now)
	require.False(t, blocked)
}
