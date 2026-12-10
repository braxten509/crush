package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
)

func subAgentUsageTestHub(t *testing.T, usage map[string]float64) (*taskHub, string, *atomic.Int32) {
	t.Helper()
	blocks := []config.FallbackBlock{
		{Type: config.FallbackUse, Provider: string(config.TypeClaudeCode), Model: "opus"},
		{Type: config.FallbackUse, Provider: string(config.TypeCodexCLI), Model: "gpt-5.6-sol"},
	}
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	h := resumeTestHub(t, c)
	c.tasks = h
	var started atomic.Int32
	h.subAgentHook = func(config.ProviderConfig, catwalk.Model) SessionAgent {
		started.Add(1)
		return newMockAgent("claude", 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
			return agentResultWithText("done"), nil
		})
	}
	return h, sid, &started
}

func TestSpawnDeniesExhaustedModelAndAllowsAvailableModel(t *testing.T) {
	usage := map[string]float64{
		"codex-cli/":           100,
		"codex-cli/codex-2":    100,
		"claude-code/":         20,
		"claude-code/claude-2": 50,
	}
	h, sid, started := subAgentUsageTestHub(t, usage)

	_, err := h.spawn(TaskRequest{Session: sid, CLI: "codex", Model: "gpt-5.6-sol", Prompt: "review"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no usage left")
	require.Zero(t, started.Load(), "exhausted model must be denied before starting a sub-agent")

	task, err := h.spawn(TaskRequest{Session: sid, CLI: "claude", Model: "opus", Prompt: "review"})
	require.NoError(t, err)
	require.Equal(t, "claude", task.CLI)
	require.Equal(t, int32(1), started.Load())
}

func TestSpawnAutoSwitchesToAccountWithRoom(t *testing.T) {
	usage := map[string]float64{
		"codex-cli/":           100,
		"codex-cli/codex-2":    15,
		"claude-code/":         10,
		"claude-code/claude-2": 10,
	}
	h, sid, started := subAgentUsageTestHub(t, usage)

	// Without an explicit --account, Crush switches to the signed-in account that has room.
	task, err := h.spawn(TaskRequest{Session: sid, CLI: "codex", Model: "gpt-5.6-sol", Prompt: "review"})
	require.NoError(t, err)
	require.Equal(t, "codex-2", task.Account)
	require.Equal(t, int32(1), started.Load())

	// With an explicit --account pointing to the exhausted login, Crush denies instead of switching.
	_, err = h.spawn(TaskRequest{Session: sid, CLI: "codex", Model: "gpt-5.6-sol", Account: "default", Prompt: "review"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no usage left")
	require.Equal(t, int32(1), started.Load())
}

func TestSpawnAllowsUnreadableMeterWhenNotKnownFull(t *testing.T) {
	usage := map[string]float64{
		"claude-code/":         10,
		"claude-code/claude-2": 10,
		"codex-cli/":           10,
		"codex-cli/codex-2":    10,
	}
	h, sid, started := subAgentUsageTestHub(t, usage)

	// Clear cached limits and make live reads fail: unreadable meter is allowed.
	for _, a := range []string{"", "claude-2"} {
		cliagent.ForgetAccountLimits(config.TypeClaudeCode, a)
	}
	usage["claude-code/"] = -1
	usage["claude-code/claude-2"] = -1

	task, err := h.spawn(TaskRequest{Session: sid, CLI: "claude", Model: "opus", Prompt: "review"})
	require.NoError(t, err)
	require.Equal(t, "claude", task.CLI)
	require.Equal(t, int32(1), started.Load())

	// Once both accounts are known out from a real refusal, an unreadable meter still denies.
	now := time.Now()
	h.c.markOut(fallback.Account{Kind: config.TypeClaudeCode, ID: ""}, "opus", errors.New("usage limit resets in 2h"), now)
	h.c.markOut(fallback.Account{Kind: config.TypeClaudeCode, ID: "claude-2"}, "opus", errors.New("usage limit resets in 2h"), now)

	_, err = h.spawn(TaskRequest{Session: sid, CLI: "claude", Model: "opus", Prompt: "review"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no usage left")
	require.Equal(t, int32(1), started.Load())
}
