package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/message"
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

func TestWatchAccountStopRule(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		useBlock(config.TypeClaudeCode, "", "opus"),
	}
	usage := map[string]float64{"claude-code/": 10, "claude-code/claude-2": 40}
	c, _ := fallbackCoordinator(t, blocks, usage, nil)
	c.cfg.Config().Options.AccountStopRules = map[string]config.AccountStopRule{
		config.AccountStopRuleKey(config.TypeClaudeCode, "claude-2"): {FiveHour: 35, Mode: config.AccountStopAny},
	}

	model := fallbackModelOf(blocks[0])
	watchCtx, stop, stopErr := watchAccountStopRule(t.Context(), c.cfg, model, nil)
	defer stop()

	// Updates for another account do not stop this turn.
	usage["claude-code/"] = 95
	_, err := cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "", true)
	require.NoError(t, err)
	require.NoError(t, watchCtx.Err())
	require.NoError(t, stopErr())

	// Updates still above the configured floor do not stop this turn.
	usage["claude-code/claude-2"] = 60 // 40% left > 35%
	_, err = cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-2", true)
	require.NoError(t, err)
	require.NoError(t, watchCtx.Err())
	require.NoError(t, stopErr())

	// Crossing the floor cancels the derived context with ErrAccountBlocked.
	usage["claude-code/claude-2"] = 66 // 34% left <= 35%
	_, err = cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-2", true)
	require.NoError(t, err)
	require.ErrorIs(t, watchCtx.Err(), context.Canceled)
	require.ErrorIs(t, stopErr(), ErrAccountBlocked)
	require.Contains(t, stopErr().Error(), "5-hour is at 34% left (stop at 35%)")

	// Calling stop afterward keeps the stop-rule error intact.
	stop()
	require.ErrorIs(t, stopErr(), ErrAccountBlocked)

	// User cancellation keeps precedence over later stop-rule trips.
	usage["claude-code/claude-2"] = 40
	_, err = cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-2", true)
	require.NoError(t, err)
	parentCtx, parentCancel := context.WithCancel(t.Context())
	watchCtx2, stop2, stopErr2 := watchAccountStopRule(parentCtx, c.cfg, model, nil)
	defer stop2()
	parentCancel()
	usage["claude-code/claude-2"] = 90
	_, err = cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-2", true)
	require.NoError(t, err)
	require.ErrorIs(t, watchCtx2.Err(), context.Canceled)
	require.NoError(t, stopErr2())
}

func TestSessionAgentRunStopsMidTurnOnStopRule(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		useBlock(config.TypeClaudeCode, "", "opus"),
	}
	usage := map[string]float64{"claude-code/": 10, "claude-code/claude-2": 40}
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	c.cfg.Config().Options.AccountStopRules = map[string]config.AccountStopRule{
		config.AccountStopRuleKey(config.TypeClaudeCode, "claude-2"): {FiveHour: 35, Mode: config.AccountStopAny},
	}

	large := &gatedStreamModel{text: "done", gate: make(chan struct{}), entered: make(chan struct{})}
	small := &finishStreamModel{text: "title"}
	sa := NewSessionAgent(SessionAgentOptions{
		Model: Model{
			Model:      large,
			ModelCfg:   fallbackModelOf(blocks[0]),
			CatwalkCfg: catwalk.Model{ID: "opus", Name: "Claude Opus", ContextWindow: 200000, DefaultMaxTokens: 10000},
		},
		HelperModel: Model{Model: small, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 10000}},
		Permissions: yoloPermissions(t.TempDir()),
		Sessions:    c.sessions,
		Messages:    c.messages,
		Cfg:         c.cfg,
	}).(*sessionAgent)

	errCh := make(chan error, 1)
	go func() {
		_, runErr := sa.Run(t.Context(), SessionAgentCall{SessionID: sid, Prompt: "keep working"})
		errCh <- runErr
	}()

	select {
	case <-large.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("run never entered Stream")
	}

	usage["claude-code/claude-2"] = 66 // 34% left <= 35%
	_, err := cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-2", true)
	require.NoError(t, err)

	select {
	case runErr := <-errCh:
		require.ErrorIs(t, runErr, ErrAccountBlocked)
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop after hitting stop rule")
	}

	msgs, err := c.messages.List(t.Context(), sid)
	require.NoError(t, err)
	var finish *message.Finish
	for _, m := range msgs {
		if m.Role == message.Assistant && m.FinishPart() != nil {
			finish = m.FinishPart()
		}
	}
	require.NotNil(t, finish)
	require.Equal(t, message.FinishReasonError, finish.Reason)
	require.Equal(t, "Account stop rule", finish.Message)
	require.Contains(t, finish.Details, "5-hour is at 34% left (stop at 35%)")
}

func TestFallbackOnAccountStopRule(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
	}
	stopErr := fmt.Errorf("%w: Codex stopped because 5-hour is at 34%% left (stop at 35%%)", ErrAccountBlocked)

	for _, mode := range []string{"interactive", "non-interactive", "sub-agent"} {
		t.Run(mode, func(t *testing.T) {
			usage := map[string]float64{"codex-cli/": 66, "claude-code/claude-2": 10}
			// Give Codex a free refill so the test proves stop rules never spend one.
			refills := map[string]int{"codex-cli/": 1}
			c, sid := fallbackCoordinator(t, blocks, usage, refills)
			c.cfg.Config().Options.AccountStopRules = map[string]config.AccountStopRule{
				config.AccountStopRuleKey(config.TypeCodexCLI, ""): {FiveHour: 35, Mode: config.AccountStopAny},
			}

			switch mode {
			case "interactive":
				require.True(t, c.fallbackOnOut(t.Context(), sid, stopErr))
				require.Equal(t, "claude-code", chatModelOf(t, c, sid).Provider)
				require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
			case "non-interactive":
				start := fallbackModelOf(blocks[0])
				require.True(t, c.nonInteractiveFallback(WithNonInteractive(t.Context()), sid, start, start, stopErr))
				require.Equal(t, "claude-code", chatModelOf(t, c, sid).Provider)
				require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
			case "sub-agent":
				hub := &taskHub{c: c, dir: t.TempDir()}
				task := &Task{ID: "worker", SessionID: sid, ChildID: sid}
				start := fallbackModelOf(blocks[0])
				next, ok := hub.subAgentFallback(t.Context(), task, start, start, stopErr)
				require.True(t, ok)
				require.Equal(t, "claude-code", next.model.ModelCfg.Provider)
				require.Equal(t, "claude-2", next.model.ModelCfg.Account)
			}

			// Stop rules must not pin a synthetic fallbackOut entry.
			c.fallback.mu.Lock()
			outCount := len(c.fallback.out)
			c.fallback.mu.Unlock()
			require.Zero(t, outCount)

			// Notices should report the stop rule instead of "ran out".
			msgs, err := c.messages.List(t.Context(), sid)
			require.NoError(t, err)
			var noticed string
			for _, m := range msgs {
				if text := m.Content().Text; text != "" {
					noticed += text + "\n"
				}
			}
			require.Contains(t, noticed, "hit its stop rule")
			require.NotContains(t, noticed, "ran out")
		})
	}
}

func TestInterruptOnToolCallSkipsWhenStopRuleTripped(t *testing.T) {
	t.Parallel()
	turn := &turn{
		a:             &sessionAgent{},
		toolCallLimit: 1,
		stopRuleErr:   func() error { return ErrAccountBlocked },
	}
	require.False(t, turn.interruptOnToolCall())
}
