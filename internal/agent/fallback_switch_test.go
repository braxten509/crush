package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fallback"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/stretchr/testify/require"
)

// fallbackCoordinator is a coordinator whose chats run on Claude and Codex
// accounts under the given order, reading usage from fake fetchers: usage
// by "kind/account" (read at each fetch, so a test can change it; below 0
// the reading fails). No real login is read, so accounts go by number, and
// the hidden request that tests an account fails unless a test sets it.
func fallbackCoordinator(t *testing.T, blocks []config.FallbackBlock, usage map[string]float64, refills map[string]int) (*coordinator, string) {
	t.Helper()
	t.Setenv("CRUSH_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("CRUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	c := newGateTestCoordinator(t, true)
	// The coordinator builds its agent's tools in the background; the config
	// changes below wait for that, or they race its reads of the models.
	_ = c.readyWg.Wait()
	cfg := c.cfg.Config()
	for _, kind := range []catwalk.Type{config.TypeClaudeCode, config.TypeCodexCLI} {
		cfg.Providers.Set(string(kind), config.ProviderConfig{ID: string(kind), Name: string(kind), Type: kind,
			Models: []catwalk.Model{{ID: "opus", Name: "Claude Opus"}, {ID: "gpt-5.6-sol", Name: "GPT-5.6 Sol"}}})
	}
	cfg.Options.Accounts = []config.Account{{ID: "claude-2", Kind: config.TypeClaudeCode}, {ID: "codex-2", Kind: config.TypeCodexCLI}}
	// Every account is signed in: the added ones and each tool's own.
	home := os.Getenv("HOME")
	for dir, login := range map[string]string{
		config.AccountDir("claude-2"): ".credentials.json", config.AccountDir("codex-2"): "auth.json",
		filepath.Join(home, ".claude"): ".credentials.json", filepath.Join(home, ".codex"): "auth.json",
	} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, login), []byte("{}"), 0o600))
	}
	cfg.Options.Fallback = &config.FallbackOrder{On: true, Blocks: blocks}

	fetch := func(kind catwalk.Type) func(ctx context.Context) ([]cliagent.Limit, error) {
		return func(ctx context.Context) ([]cliagent.Limit, error) {
			key := string(kind) + "/" + cliagent.LimitAccount(ctx)
			if usage[key] < 0 {
				return nil, errors.New("claude login expired")
			}
			cliagent.ReportRefills(ctx, refills[key])
			return []cliagent.Limit{{Name: "5h", Used: usage[key], ResetsAt: time.Now().Add(time.Hour)}}, nil
		}
	}
	t.Cleanup(cliagent.SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]cliagent.Limit, error){
		config.TypeClaudeCode: fetch(config.TypeClaudeCode), config.TypeCodexCLI: fetch(config.TypeCodexCLI),
	}))
	for _, a := range []string{"", "claude-2"} {
		_, err := cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, a, true)
		require.NoError(t, err)
	}
	for _, a := range []string{"", "codex-2"} {
		_, err := cliagent.RefreshAccountLimits(t.Context(), config.TypeCodexCLI, a, true)
		require.NoError(t, err)
	}
	c.limitRetries.poll = time.Millisecond
	c.fallback.send = func(string) {} // never start a real CLI
	sess, err := c.sessions.Create(t.Context(), "fallback")
	require.NoError(t, err)
	setChatModel(t, c, sess.ID, fallbackModelOf(blocks[0]))
	return c, sess.ID
}

func fallbackModelOf(b config.FallbackBlock) config.SelectedModel {
	return config.SelectedModel{Provider: b.Provider, Model: b.Model, Account: b.Account}
}

func useBlock(kind catwalk.Type, account, model string) config.FallbackBlock {
	return config.FallbackBlock{Type: config.FallbackUse, Provider: string(kind), Model: model, Account: account}
}

// chatModelOf is the model the chat runs on.
func chatModelOf(t *testing.T, c *coordinator, sessionID string) config.SelectedModel {
	t.Helper()
	chat, err := c.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	var m config.SelectedModel
	require.NoError(t, json.Unmarshal(chat.Model, &m))
	return m
}

func setChatModel(t *testing.T, c *coordinator, sessionID string, m config.SelectedModel) {
	t.Helper()
	data, err := json.Marshal(m)
	require.NoError(t, err)
	_, err = c.sessions.SetModel(t.Context(), sessionID, data)
	require.NoError(t, err)
}

func chatLines(t *testing.T, c *coordinator, sessionID string) []string {
	msgs, err := c.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	var lines []string
	for _, m := range msgs {
		if m.Role == message.System {
			lines = append(lines, m.Content().String())
		}
	}
	return lines
}

// requireMoveLines checks the chat has one line per move, each naming
// where the chat went (or what it waits for).
func requireMoveLines(t *testing.T, lines []string, destinations ...string) {
	t.Helper()
	require.Len(t, lines, len(destinations))
	for i, destination := range destinations {
		require.Contains(t, lines[i], destination)
	}
}

var errOut = errors.New("You've hit your session limit · resets 11:59pm")

// The owner's example: Claude 1 runs out, the chat moves to Claude 2 with
// a line saying so, and continues there.
func TestRunningOutSwitchesToTheNextAccountAndContinues(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		{Type: config.FallbackWait, Kind: config.TypeClaudeCode},
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
	}
	c, sid := fallbackCoordinator(t, blocks, map[string]float64{"claude-code/": 100}, nil)
	sent := make(chan string, 1)
	c.fallback.send = func(id string) { sent <- id }

	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
	requireMoveLines(t, chatLines(t, c, sid), "Claude 2")
	// The chat is continued at once.
	select {
	case id := <-sent:
		require.Equal(t, sid, id)
	case <-time.After(5 * time.Second):
		t.Fatal("the chat was not continued")
	}
}

// The owner's report (2026-11-13): Fable ran out on an account whose other
// usage had plenty left, and every chat on its Opus was moved away. A
// model's own limit leaves the account's other models where they are.
func TestAModelsOwnLimitLeavesTheAccountsOtherModels(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
	}
	c, sid := fallbackCoordinator(t, blocks, map[string]float64{}, nil)
	setChatModel(t, c, sid, config.SelectedModel{Provider: string(config.TypeClaudeCode), Model: "fable"})
	c.fallbackOnOut(t.Context(), sid, errors.New("You've hit your Fable limit · resets 11:59pm"))

	// The user picks Opus on the same account: it has room, the chat stays.
	setChatModel(t, c, sid, fallbackModelOf(blocks[0]))
	c.fallbackBeforeTurn(t.Context(), sid)
	require.Equal(t, "", chatModelOf(t, c, sid).Account)

	// A limit of the whole account still moves every model on it.
	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
}

func TestWaitBlockWaitsThenReturnsToTheAccount(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		{Type: config.FallbackWait, Kind: config.TypeClaudeCode},
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
	}
	usage := map[string]float64{"claude-code/": 100, "claude-code/claude-2": 100}
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	setChatModel(t, c, sid, fallbackModelOf(blocks[1]))
	clock := &fakeClock{now: time.Now()}
	c.limitRetries.now = clock.Now

	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	requireMoveLines(t, chatLines(t, c, sid), "Claude 1")
	require.Len(t, c.limitRetries.pending, 1)
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account, "nothing moves before the refill")

	sent := make(chan string, 1)
	c.fallback.send = func(id string) { sent <- id }
	usage["claude-code/"] = 0 // refilled
	clock.Set(time.Now().Add(25 * time.Hour))
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the chat was not continued after the refill")
	}
	require.Equal(t, "", chatModelOf(t, c, sid).Account)
}

// The five-hour limit on Claude 1 resets first, but its weekly limit
// still blocks work. The chat should wake on Claude 2 instead.
func TestExhaustedChatResumesOnFirstUsableAccount(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
	}
	c, sid := fallbackCoordinator(t, blocks, nil, nil)
	setChatModel(t, c, sid, fallbackModelOf(blocks[2]))
	start := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: start}
	c.fallback.now, c.limitRetries.now = clock.Now, clock.Now
	t.Cleanup(func() { c.limitRetries.drop(sid) })
	refill := start.Add(17 * time.Minute)
	// The fresh meter agrees with the saved reset times, then reports room
	// after the corresponding window opens.
	t.Cleanup(cliagent.SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]cliagent.Limit, error){
		config.TypeClaudeCode: func(ctx context.Context) ([]cliagent.Limit, error) {
			if cliagent.LimitAccount(ctx) == "claude-2" {
				return []cliagent.Limit{{Name: "5h", Used: 100, ResetsAt: refill}}, nil
			}
			return []cliagent.Limit{{Name: "5h", Used: 100, ResetsAt: start.Add(5 * time.Minute)}, {Name: "Weekly", Used: 100, ResetsAt: start.Add(24 * time.Hour)}}, nil
		},
	}))
	sent := make(chan string, 1)
	c.fallback.send = func(id string) { sent <- id }
	require.True(t, c.handleAccountError(t.Context(), sid, fallbackModelOf(blocks[2]), errors.New("usage limit resets in 4h")))
	waits := readPendingFile(t, c).Waits
	require.Len(t, waits, 1)
	require.Equal(t, "claude-2", waits[0].Account)
	require.True(t, waits[0].At.Equal(refill.Add(limitRetryDelay)))
	requireMoveLines(t, chatLines(t, c, sid), "Claude 2")
	clock.Set(waits[0].At)
	select {
	case id := <-sent:
		require.Equal(t, sid, id)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting chat did not resume")
	}
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
}

func TestRefillFirstSpendsACodexRefill(t *testing.T) {
	first := useBlock(config.TypeCodexCLI, "codex-2", "gpt-5.6-sol")
	first.RefillFirst = true
	blocks := []config.FallbackBlock{first, useBlock(config.TypeClaudeCode, "", "opus")}
	c, sid := fallbackCoordinator(t, blocks, map[string]float64{"codex-cli/codex-2": 100}, map[string]int{"codex-cli/codex-2": 1})
	asked := ""
	t.Cleanup(cliagent.SetConsumeRefillForTest(func(_ context.Context, account string) (string, error) {
		asked = account
		return "reset", nil
	}))
	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	require.Equal(t, "codex-2", asked)
	require.Equal(t, "codex-2", chatModelOf(t, c, sid).Account, "the chat stays on the refilled account")
	requireMoveLines(t, chatLines(t, c, sid), "Codex 2")
}

func TestFailedRefillMovesOn(t *testing.T) {
	first := useBlock(config.TypeCodexCLI, "codex-2", "gpt-5.6-sol")
	first.RefillFirst = true
	blocks := []config.FallbackBlock{first, useBlock(config.TypeClaudeCode, "", "opus")}
	c, sid := fallbackCoordinator(t, blocks, map[string]float64{"codex-cli/codex-2": 100}, map[string]int{"codex-cli/codex-2": 1})
	t.Cleanup(cliagent.SetConsumeRefillForTest(func(context.Context, string) (string, error) { return "noCredit", nil }))
	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	require.Equal(t, config.SelectedModel{Provider: "claude-code", Model: "opus"}, config.SelectedModel{Provider: chatModelOf(t, c, sid).Provider, Model: chatModelOf(t, c, sid).Model, Account: chatModelOf(t, c, sid).Account})
}

func TestComeBackSwitchesBackBeforeATurn(t *testing.T) {
	first := useBlock(config.TypeClaudeCode, "", "opus")
	first.ComeBack = true
	blocks := []config.FallbackBlock{first, useBlock(config.TypeClaudeCode, "claude-2", "opus")}
	usage := map[string]float64{"claude-code/": 20}
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	setChatModel(t, c, sid, fallbackModelOf(blocks[1]))
	// Claude 2 still has room: the chat stays (owner, 2026-10-25).
	c.fallbackBeforeTurn(t.Context(), sid)
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
	require.Empty(t, chatLines(t, c, sid))

	usage["claude-code/claude-2"] = 100
	_, err := cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-2", true)
	require.NoError(t, err)
	c.fallbackBeforeTurn(t.Context(), sid)
	require.Equal(t, "", chatModelOf(t, c, sid).Account)
	requireMoveLines(t, chatLines(t, c, sid), "Claude 1")
}

func TestAnErrorThatIsNotAUsageLimitLeavesTheChat(t *testing.T) {
	blocks := []config.FallbackBlock{useBlock(config.TypeClaudeCode, "", "opus"), useBlock(config.TypeClaudeCode, "claude-2", "opus")}
	c, sid := fallbackCoordinator(t, blocks, nil, nil)
	require.False(t, c.fallbackOnOut(t.Context(), sid, errors.New("connection reset by peer")))
	require.Equal(t, "", chatModelOf(t, c, sid).Account)
	require.Empty(t, chatLines(t, c, sid))
}

func TestOtherAccountsFirstKeepsModelWithoutAList(t *testing.T) {
	cur := useBlock(config.TypeClaudeCode, "", "opus")
	c, sid := fallbackCoordinator(t, []config.FallbackBlock{cur}, nil, nil)
	c.cfg.Config().Options.Fallback = &config.FallbackOrder{AccountsFirst: true}
	selected := fallbackModelOf(cur)
	selected.ReasoningEffort = "high"
	setChatModel(t, c, sid, selected)
	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	selected.Account = "claude-2"
	require.Equal(t, selected, chatModelOf(t, c, sid))
}

// Before a chat moves to an account, the account is checked quietly (owner,
// 2026-10-21): Claude 2's last reading had room, but it is used up now, so
// the chat goes on to Codex, and its one line names only where it went.
func TestASwitchSkipsAnAccountWithNoRoomLeft(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
	}
	usage := map[string]float64{"claude-code/": 100}
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	usage["claude-code/claude-2"] = 100 // used up since its last reading
	// Codex refilled while Crush still showed it as full.
	cliagent.StoreAccountLimits(config.TypeCodexCLI, "", []cliagent.Limit{{Name: "5h", Used: 100}}, 0)

	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	require.Equal(t, config.SelectedModel{Provider: "codex-cli", Model: "gpt-5.6-sol", ChosenProvider: "claude-code", ChosenModel: "opus"}, chatModelOf(t, c, sid))
	requireMoveLines(t, chatLines(t, c, sid), "Codex 1")
}

// A meter failure must never cause a blind switch (owner, 2026-12-06): prefer
// confirmed destinations, and stay put / wait when no account confirms room.
func TestUnknownFallbackUsageIsNeverPickedBlindly(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
	}
	for _, worker := range []bool{false, true} {
		for _, otherUsed := range []float64{0, 100} {
			t.Run(fmt.Sprintf("worker=%t/other-used=%g", worker, otherUsed), func(t *testing.T) {
				usage := map[string]float64{"claude-code/": 100, "codex-cli/": otherUsed}
				c, sid := fallbackCoordinator(t, blocks, usage, nil)
				c.cfg.Config().Options.Fallback.AccountsFirst = true
				usage["claude-code/claude-2"] = -1
				if otherUsed == 0 {
					if worker {
						hub := &taskHub{c: c, dir: t.TempDir()}
						task := &Task{ID: "worker", SessionID: sid, ChildID: sid}
						start := fallbackModelOf(blocks[0])
						next, ok := hub.subAgentFallback(t.Context(), task, start, start, errOut)
						require.True(t, ok)
						require.Equal(t, "codex-cli", next.model.ModelCfg.Provider)
					} else {
						require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
						require.Equal(t, "codex-cli", chatModelOf(t, c, sid).Provider)
					}
					return
				}
				if worker {
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					hub := &taskHub{c: c, dir: t.TempDir()}
					task := &Task{ID: "worker", SessionID: sid, ChildID: sid}
					start := fallbackModelOf(blocks[0])
					_, ok := hub.subAgentFallback(ctx, task, start, start, errOut)
					require.False(t, ok)
					return
				}
				// Interactive chat stays on its current account (planning a wait) instead
				// of switching to claude-2 whose live usage could not be read.
				c.fallbackOnOut(t.Context(), sid, errOut)
				require.Equal(t, "", chatModelOf(t, c, sid).Account)
				require.Equal(t, "claude-code", chatModelOf(t, c, sid).Provider)
			})
		}
	}
}

// The owner's example (2026-10-21): each picked model has its own list.
// A chat picked on GPT follows GPT's list (on to Claude 2), where every
// other model's list has nothing after GPT; the picked model stays its
// start after the move. A sub-agent started on GPT follows the same list.
func TestEachPickedModelFollowsItsOwnList(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
	}
	c, sid := fallbackCoordinator(t, blocks, map[string]float64{"codex-cli/": 100}, nil)
	cfg := c.cfg.Config()
	cfg.Options.Fallback.Lists = []config.FallbackList{{Provider: string(config.TypeCodexCLI), Model: "gpt-5.6-sol", Blocks: []config.FallbackBlock{
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
	}}}
	gpt := fallbackModelOf(blocks[1])
	setChatModel(t, c, sid, gpt)

	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	got := chatModelOf(t, c, sid)
	require.Equal(t, [3]string{"claude-code", "opus", "claude-2"}, [3]string{got.Provider, got.Model, got.Account})
	require.Equal(t, [2]string{"codex-cli", "gpt-5.6-sol"}, [2]string{got.ChosenProvider, got.ChosenModel}, "the picked model stays the start")

	hub := &taskHub{c: c, dir: t.TempDir()}
	task := &Task{ID: "t1", SessionID: sid, ChildID: sid}
	next, ok := hub.subAgentFallback(t.Context(), task, gpt, gpt, errOut)
	require.True(t, ok, "a sub-agent started on GPT follows GPT's list")
	require.Equal(t, [2]string{"opus", "claude-2"}, [2]string{next.model.ModelCfg.Model, next.model.ModelCfg.Account})
	require.Equal(t, "opus", task.Model)
}

// A sub-agent whose account ran out with nowhere to go ends at once as
// failed, and its parent is told it is out of usage, instead of waiting for
// the refill inside its run (owner, 2026-12-10).
func TestSubAgentOutOfUsageFailsInsteadOfWaiting(t *testing.T) {
	blocks := []config.FallbackBlock{useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol")}
	c, _ := fallbackCoordinator(t, blocks, map[string]float64{"codex-cli/": 100, "codex-cli/codex-2": 100}, nil)
	c.cfg.Config().Options.Fallback.AccountsFirst = true
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	notified := make(chan string, 1)
	c.mainAgent = &sessionRunFakeAgent{SessionAgent: c.mainAgent, run: func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		select {
		case notified <- call.Prompt:
		default:
		}
		return fakeSessionReply(call, "received"), nil
	}}
	runs := pubsub.NewBroker[notify.RunComplete]()
	t.Cleanup(runs.Shutdown)
	c.runComplete = runs
	parent, err := c.sessions.Create(ctx, "parent")
	require.NoError(t, err)
	child, err := c.sessions.CreateTaskSession(ctx, "worker", parent.ID, "worker")
	require.NoError(t, err)
	events := pubsub.NewBroker[Task]()
	t.Cleanup(events.Shutdown)
	h := &taskHub{c: c, dir: t.TempDir(), tasks: map[string]*Task{}, cancels: map[string]context.CancelFunc{}, events: events}
	c.tasks = h
	codex, ok := c.cfg.Config().Providers.Get(string(config.TypeCodexCLI))
	require.True(t, ok)
	worker := newMockAgent("codex", 4096, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
		return nil, errOut
	})
	_, err = h.start(ctx, func() {}, &Task{SessionID: parent.ID, ChildID: child.ID, Status: TaskRunning}, worker, Model{ModelCfg: fallbackModelOf(blocks[0])}, codex, "review")
	require.NoError(t, err)

	var result string
	select {
	case result = <-notified:
	case <-ctx.Done():
		t.Fatal("the sub-agent waited for a refill instead of failing")
	}
	_, status, ok := ParseTaskNotification(result)
	require.True(t, ok)
	require.Equal(t, string(TaskFailed), status)
	require.Contains(t, result, "out of usage")
	require.Contains(t, result, errOut.Error(), "the parent also sees the provider's own words")
}

// opusOrder is the owner's real order (2026-10-22): a list for Claude Opus
// with three Claude accounts at high effort, the first two marked "come
// back", and an empty list for every other model. A chat starts on Opus on
// the owner's own login, the list's second block.
func opusOrder(t *testing.T, usage map[string]float64) (*coordinator, string, *fakeClock) {
	t.Helper()
	list := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-3", "opus"),
	}
	for i := range list {
		list[i].Effort = "high"
	}
	list[0].ComeBack, list[1].ComeBack = true, true
	c, sid := fallbackCoordinator(t, list[1:2], usage, nil)
	cfg := c.cfg.Config()
	cfg.Options.Accounts = append(cfg.Options.Accounts, config.Account{ID: "claude-3", Kind: config.TypeClaudeCode})
	require.NoError(t, os.MkdirAll(config.AccountDir("claude-3"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(config.AccountDir("claude-3"), ".credentials.json"), []byte("{}"), 0o600))
	_, err := cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-3", true)
	require.NoError(t, err)
	cfg.Options.Fallback = &config.FallbackOrder{On: true, Lists: []config.FallbackList{{Provider: string(config.TypeClaudeCode), Model: "opus", Blocks: list}}}
	clock := &fakeClock{now: time.Now()}
	c.fallback.now = clock.Now
	c.limitRetries.now = clock.Now
	return c, sid, clock
}

// where is the chat's account and effort, and the model whose list it
// follows.
func where(t *testing.T, c *coordinator, sid string) [3]string {
	m := chatModelOf(t, c, sid)
	provider, model := fallback.Chosen(m)
	return [3]string{m.Account, m.ReasoningEffort, provider + "/" + model}
}

// The owner's order walked through: back to account 1 before the first
// turn, on to 2 and then 3 as each runs out, then back to 2 once it
// refills while 1 is still out, then back to 1.
func TestTheOwnersOpusOrderStepByStep(t *testing.T) {
	usage := map[string]float64{}
	c, sid, clock := opusOrder(t, usage)
	start := clock.Now()

	// Account 2 has room too, but the chat never moves up while its own
	// account has room (owner, 2026-10-25).
	c.fallbackBeforeTurn(t.Context(), sid)
	require.Equal(t, [3]string{"", "", "claude-code/opus"}, where(t, c, sid), "account 1 has room: the chat stays on it")

	usage["claude-code/"] = 100
	require.True(t, c.fallbackOnOut(t.Context(), sid, errors.New("You've hit your limit · resets in 3h")))
	require.Equal(t, [3]string{"claude-2", "high", "claude-code/opus"}, where(t, c, sid), "out: up to the come-back account with room")

	usage["claude-code/claude-2"] = 100
	require.True(t, c.fallbackOnOut(t.Context(), sid, errors.New("You've hit your limit · resets in 2h")))
	require.Equal(t, [3]string{"claude-3", "high", "claude-code/opus"}, where(t, c, sid))

	// Account 2 refilled (2h on) while account 3 still has room: stay.
	usage["claude-code/claude-2"] = 0
	_, err := cliagent.RefreshAccountLimits(t.Context(), config.TypeClaudeCode, "claude-2", true)
	require.NoError(t, err)
	clock.Set(start.Add(2*time.Hour + time.Minute))
	c.fallbackBeforeTurn(t.Context(), sid)
	require.Equal(t, [3]string{"claude-3", "high", "claude-code/opus"}, where(t, c, sid))

	// Account 3 runs out: back up to account 2.
	usage["claude-code/claude-3"] = 100
	require.True(t, c.fallbackOnOut(t.Context(), sid, errors.New("You've hit your limit · resets in 5h")))
	require.Equal(t, [3]string{"claude-2", "high", "claude-code/opus"}, where(t, c, sid))

	requireMoveLines(t, chatLines(t, c, sid), "Claude 2", "Claude 3", "Claude 2")
}

// Every chat owns its model (owner, 2026-10-24): when one chat runs out,
// only that chat moves; another chat and the old shared model stay put.
func TestRunningOutMovesOnlyThatChat(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
	}
	c, sid := fallbackCoordinator(t, blocks, map[string]float64{"claude-code/": 100}, nil)
	shared := config.SelectedModel{Provider: "codex-cli", Model: "gpt-5.6-sol"}
	other, err := c.sessions.Create(t.Context(), "other chat")
	require.NoError(t, err)
	setChatModel(t, c, other.ID, shared)

	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut), "the chat's own model is in the order")
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
	require.Equal(t, shared, chatModelOf(t, c, other.ID), "another chat keeps its model")
	require.NotContains(t, c.cfg.Config().Models, config.SelectedModelTypeChat, "no shared model is written")
}

// A refill that fails before a turn only moves the chat when an account has
// room: it never plans a wait and a later "continue" the user did not ask
// for.
func TestAFailedRefillBeforeATurnPlansNoWait(t *testing.T) {
	first := useBlock(config.TypeCodexCLI, "codex-2", "gpt-5.6-sol")
	first.RefillFirst = true
	first.MoveAtPercent = 50
	blocks := []config.FallbackBlock{
		first,
		useBlock(config.TypeClaudeCode, "", "opus"),
		{Type: config.FallbackWait, Kind: config.TypeClaudeCode},
	}
	usage := map[string]float64{"codex-cli/codex-2": 60, "claude-code/": 100}
	c, sid := fallbackCoordinator(t, blocks, usage, map[string]int{"codex-cli/codex-2": 1})
	t.Cleanup(cliagent.SetConsumeRefillForTest(func(context.Context, string) (string, error) { return "noCredit", nil }))
	sent := 0
	c.fallback.send = func(string) { sent++ }

	c.fallbackBeforeTurn(t.Context(), sid)
	require.Empty(t, chatLines(t, c, sid), "no wait is announced")
	require.Empty(t, c.limitRetries.pending, "no wait is planned")
	require.Zero(t, sent)
	require.Equal(t, "codex-2", chatModelOf(t, c, sid).Account)
}

// A background job or queued follow-up arriving mid-turn must not switch the
// chat's saved account while the active turn is still running on the old one.
func TestBusyChatDoesNotSwitchAccountBeforeTurn(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
	}
	c, sid := fallbackCoordinator(t, blocks, map[string]float64{"claude-code/": 100}, nil)
	sa := c.currentAgent().(*sessionAgent)
	sa.activeRequests.Set(sid, &activeCancel{cancel: func() {}})
	defer sa.activeRequests.Del(sid)

	c.fallbackBeforeTurn(t.Context(), sid)
	require.Equal(t, "", chatModelOf(t, c, sid).Account)
	require.Empty(t, chatLines(t, c, sid))

	sa.activeRequests.Del(sid)
	c.fallbackBeforeTurn(t.Context(), sid)
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
}

// A limit error blames the account that actually ran the turn, not a newer
// account saved on the chat meanwhile.
func TestLimitErrorBlamesAccountThatRan(t *testing.T) {
	usage := map[string]float64{}
	c, sid, _ := opusOrder(t, usage)
	ran := chatModelOf(t, c, sid)
	newer := ran
	newer.Account = "claude-2"
	setChatModel(t, c, sid, newer)

	require.True(t, c.handleAccountError(t.Context(), sid, ran, errOut))
	require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
	require.Empty(t, chatLines(t, c, sid))
	require.Empty(t, c.limitRetries.pending)

	c.fallback.mu.Lock()
	_, firstOut := c.fallback.out[outKey{acct: fallback.Account{Kind: config.TypeClaudeCode, ID: ""}}]
	_, secondOut := c.fallback.out[outKey{acct: fallback.Account{Kind: config.TypeClaudeCode, ID: "claude-2"}}]
	c.fallback.mu.Unlock()
	require.True(t, firstOut, "the account that ran must be marked out")
	require.False(t, secondOut, "the newer saved account must not be blamed")
}

// Antigravity's out-of-usage errors (including exhausted model quota, low AI
// credits, and empty prepaid balance) must trigger the fallback order.
func TestAGYUsageErrorsTriggerFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		errText    string
		rpcData    string
		stayOnAGY  bool
		knownReset bool
	}{
		{
			name:       "individual quota with reset",
			errText:    "agy: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 1h20m26s.",
			knownReset: true,
		},
		{
			name:    "exhausted model quota",
			errText: "agy: You have exhausted your quota on this model.",
		},
		{
			name:    "low AI credits",
			errText: "agy: Your AI credits balance is too low to continue.",
		},
		{
			name:    "empty prepaid balance",
			errText: "agy: Your organization's prepaid balance is insufficient. Contact your administrator to add funds.",
		},
		{
			name:       "ACP quota error",
			rpcData:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached.","details":"Resets in 51h19m0s."}}`,
			knownReset: true,
		},
		{
			name:      "ACP unrelated error",
			rpcData:   `{"error":{"code":500,"message":"Transport closed"},"request":{"prompt":"why was my quota exhausted?"}}`,
			stayOnAGY: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks := []config.FallbackBlock{
				useBlock(config.TypeClaudeCode, "", "opus"),
				useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
			}
			c, sid := fallbackCoordinator(t, blocks, nil, nil)
			cfg := c.cfg.Config()
			cfg.Providers.Set(string(config.TypeAGYCLI), config.ProviderConfig{
				ID:     string(config.TypeAGYCLI),
				Name:   string(config.TypeAGYCLI),
				Type:   config.TypeAGYCLI,
				Models: []catwalk.Model{{ID: "gemini-4-neon-high", Name: "Gemini 4 Neon (High)"}},
			})
			agyOrder := []config.FallbackBlock{
				useBlock(config.TypeAGYCLI, "", "gemini-4-neon-high"),
				useBlock(config.TypeClaudeCode, "", "opus"),
			}
			cfg.Options.Fallback = &config.FallbackOrder{On: true, Blocks: agyOrder}
			setChatModel(t, c, sid, fallbackModelOf(agyOrder[0]))

			err := errors.New(tc.errText)
			if tc.rpcData != "" {
				err = replayAGYError(t, tc.rpcData)
			}
			switched := c.handleAccountError(t.Context(), sid, fallbackModelOf(agyOrder[0]), err)
			if tc.stayOnAGY {
				require.False(t, switched)
				require.Equal(t, fallbackModelOf(agyOrder[0]), chatModelOf(t, c, sid))
				return
			}
			require.True(t, switched)
			got := chatModelOf(t, c, sid)
			require.Equal(t, string(config.TypeClaudeCode), got.Provider)
			require.Equal(t, "opus", got.Model)

			c.fallback.mu.Lock()
			out, marked := c.fallback.out[outKey{acct: fallback.Account{Kind: config.TypeAGYCLI}, model: "gemini-4-neon-high"}]
			c.fallback.mu.Unlock()
			require.True(t, marked)
			require.Equal(t, tc.knownReset, out.known)
		})
	}
}

// replayAGYError runs the real AGY client against a local ACP peer. Using
// incoming request IDs lets the client change its initialization sequence.
func replayAGYError(t *testing.T, data string) error {
	t.Helper()
	bin := filepath.Join(os.Getenv("HOME"), ".local", "bin")
	require.NoError(t, os.MkdirAll(bin, 0o700))
	const peer = `#!/usr/bin/env python3
import json, os, sys
for line in sys.stdin:
    req = json.loads(line)
    if "id" not in req:
        continue
    reply = {"jsonrpc": "2.0", "id": req["id"]}
    if req["method"] == "session/prompt":
        reply["error"] = {"code": -32603, "message": "Internal error", "data": json.loads(os.environ["AGY_TEST_ERROR"])}
    else:
        reply["result"] = {"initialize": {"protocolVersion": 1}, "session/new": {"sessionId": "fixture"}}.get(req["method"], {})
    print(json.dumps(reply), flush=True)
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "agy"), []byte(peer), 0o700))
	m := cliagent.Model{Kind: config.TypeAGYCLI, ID: "gemini-4-neon-high", Dir: t.TempDir()}
	err := m.Run(t.Context(), cliagent.Turn{
		Prompt: "hello", NoTools: true, Env: []string{"AGY_TEST_ERROR=" + data},
		Emit: func(cliagent.Event) error { return nil },
	})
	require.Error(t, err)
	return err
}

func TestNonInteractiveFallbackSameModel(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
		useBlock(config.TypeCodexCLI, "codex-2", "gpt-5.6-sol"),
		useBlock(config.TypeClaudeCode, "", "opus"),
	}
	usage := map[string]float64{
		"codex-cli/":        100,
		"codex-cli/codex-2": 20,
		"claude-code/":      10,
	}
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	c.cfg.Config().Options.FallbackSameModel = true

	// Non-interactive turn moves off a full account before starting.
	niCtx := WithNonInteractive(t.Context())
	c.fallbackBeforeTurn(niCtx, sid)
	got := chatModelOf(t, c, sid)
	require.Equal(t, string(config.TypeCodexCLI), got.Provider)
	require.Equal(t, "gpt-5.6-sol", got.Model)
	require.Equal(t, "codex-2", got.Account)

	// When the last same-model account runs out, FallbackSameModel refuses to
	// switch to Claude Opus even though Claude Opus is next in the fallback list.
	usage["codex-cli/codex-2"] = 100
	moved := c.nonInteractiveFallback(niCtx, sid, fallbackModelOf(blocks[0]), got, errors.New("You've hit your usage limit."))
	require.False(t, moved)
	require.Equal(t, "codex-2", chatModelOf(t, c, sid).Account)
	require.Equal(t, string(config.TypeCodexCLI), chatModelOf(t, c, sid).Provider)

	// Mid-run fallback switches synchronously when another same-model account has room.
	usage["codex-cli/"] = 10
	setChatModel(t, c, sid, fallbackModelOf(blocks[0]))
	usage["codex-cli/"] = 100
	usage["codex-cli/codex-2"] = 15
	moved = c.nonInteractiveFallback(niCtx, sid, fallbackModelOf(blocks[0]), fallbackModelOf(blocks[0]), errors.New("You've hit your usage limit."))
	require.True(t, moved)
	got = chatModelOf(t, c, sid)
	require.Equal(t, string(config.TypeCodexCLI), got.Provider)
	require.Equal(t, "gpt-5.6-sol", got.Model)
	require.Equal(t, "codex-2", got.Account)
}

func TestFallbackOverridesAccountsFirstInNormalAndBenchRuns(t *testing.T) {
	// Opus has a fallback list going straight from Claude 1 to Codex 1,
	// intentionally leaving Claude 2 out. Even with AccountsFirst enabled,
	// normal runs follow Codex 1 and Bug Bench (FallbackSameModel) refuses to
	// jump to the unlisted Claude 2 account.
	opusList := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
	}
	usage := map[string]float64{
		"claude-code/":         100,
		"claude-code/claude-2": 5,
		"codex-cli/":           10,
	}
	c, sid := fallbackCoordinator(t, opusList, usage, nil)
	c.cfg.Config().Options.Fallback = &config.FallbackOrder{
		On:            true,
		AccountsFirst: true,
		Lists: []config.FallbackList{
			{Provider: string(config.TypeClaudeCode), Model: "opus", Blocks: opusList},
		},
	}
	start := fallbackModelOf(opusList[0])
	setChatModel(t, c, sid, start)

	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	got := chatModelOf(t, c, sid)
	require.Equal(t, string(config.TypeCodexCLI), got.Provider)
	require.Equal(t, "gpt-5.6-sol", got.Model)

	// In Bug Bench (FallbackSameModel), Opus's list still overrides AccountsFirst
	// even though Codex 1 is filtered out, so it does not touch unlisted Claude 2.
	c2, sid2 := fallbackCoordinator(t, opusList, usage, nil)
	c2.cfg.Config().Options.Fallback = &config.FallbackOrder{
		On:            true,
		AccountsFirst: true,
		Lists: []config.FallbackList{
			{Provider: string(config.TypeClaudeCode), Model: "opus", Blocks: opusList},
		},
	}
	c2.cfg.Config().Options.FallbackSameModel = true
	setChatModel(t, c2, sid2, start)

	niCtx := WithNonInteractive(t.Context())
	require.False(t, c2.nonInteractiveFallback(niCtx, sid2, start, start, errOut))
	require.Equal(t, "", chatModelOf(t, c2, sid2).Account)
}

func TestAccountsFirstStillRunsForModelsWithoutFallback(t *testing.T) {
	// Only Codex has a fallback list; Claude Opus is unlisted, so AccountsFirst
	// still falls back to Claude 2 in both normal and Bug Bench runs.
	usage := map[string]float64{
		"claude-code/":         100,
		"claude-code/claude-2": 10,
	}
	for _, bench := range []bool{false, true} {
		t.Run(fmt.Sprintf("bench=%t", bench), func(t *testing.T) {
			startBlock := useBlock(config.TypeClaudeCode, "", "opus")
			c, sid := fallbackCoordinator(t, []config.FallbackBlock{startBlock}, usage, nil)
			c.cfg.Config().Options.Fallback = &config.FallbackOrder{
				On:            true,
				AccountsFirst: true,
				Lists: []config.FallbackList{
					{Provider: string(config.TypeCodexCLI), Model: "gpt-5.6-sol", Blocks: []config.FallbackBlock{useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol")}},
				},
			}
			c.cfg.Config().Options.FallbackSameModel = bench
			start := config.SelectedModel{Provider: string(config.TypeClaudeCode), Model: "opus"}
			setChatModel(t, c, sid, start)

			if bench {
				require.True(t, c.nonInteractiveFallback(WithNonInteractive(t.Context()), sid, start, start, errOut))
			} else {
				require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
			}
			require.Equal(t, "claude-2", chatModelOf(t, c, sid).Account)
		})
	}
}

// Seamless switching (owner, 2026-12-06): the desktop hides what a move
// leaves behind, going by marks the engine saves. A move marks its line and
// the error on the reply it cut short; a line saying the chat waits stays
// unmarked, so it is always shown.
func TestASwitchMarksWhatSeamlessSwitchingHides(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeClaudeCode, "", "opus"),
		useBlock(config.TypeClaudeCode, "claude-2", "opus"),
		{Type: config.FallbackWait, Kind: config.TypeClaudeCode},
	}
	usage := map[string]float64{"claude-code/": 100}
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	reply, err := c.messages.Create(t.Context(), sid, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.TextContent{Text: "Half done"},
			message.Finish{Reason: message.FinishReasonError, Message: "Usage limit", FallbackPending: true},
		},
	})
	require.NoError(t, err)

	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	usage["claude-code/claude-2"] = 100
	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))

	cut, err := c.messages.Get(t.Context(), reply.ID)
	require.NoError(t, err)
	require.True(t, cut.FinishPart().Fallback, "the cut-off reply's error is marked")
	msgs, err := c.messages.List(t.Context(), sid)
	require.NoError(t, err)
	var marks []bool
	for _, m := range msgs {
		if m.Role == message.System {
			marks = append(marks, m.Content().Fallback)
		}
	}
	require.Equal(t, []bool{true, false}, marks, "the switch line is marked, the wait line is not")
}

func TestFallbackCodexCreditsToggle(t *testing.T) {
	blocks := []config.FallbackBlock{
		useBlock(config.TypeCodexCLI, "", "gpt-5.6-sol"),
		useBlock(config.TypeCodexCLI, "codex-2", "gpt-5.6-sol"),
	}
	usage := map[string]float64{
		"codex-cli/":        100,
		"codex-cli/codex-2": 100,
	}
	// Default (credits allowed): fallback switches to codex-2 even at 100% bar.
	c, sid := fallbackCoordinator(t, blocks, usage, nil)
	cliagent.StoreAccountCredits(config.TypeCodexCLI, "codex-2", "233.50", false)
	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	require.Equal(t, "codex-2", chatModelOf(t, c, sid).Account)

	// Per-run override off (Bug Bench default): fallback does not switch to codex-2.
	off := false
	c2, sid2 := fallbackCoordinator(t, blocks, usage, nil)
	cliagent.StoreAccountCredits(config.TypeCodexCLI, "codex-2", "233.50", false)
	c2.cfg.Config().Options.FallbackUseCredits = &off
	c2.fallbackOnOut(t.Context(), sid2, errOut)
	require.Equal(t, "", chatModelOf(t, c2, sid2).Account)

	// Global FallbackOrder toggle off (normal Crush Settings toggle): also blocks credits.
	c3, sid3 := fallbackCoordinator(t, blocks, usage, nil)
	cliagent.StoreAccountCredits(config.TypeCodexCLI, "codex-2", "233.50", false)
	c3.cfg.Config().Options.Fallback.UseCredits = &off
	c3.fallbackOnOut(t.Context(), sid3, errOut)
	require.Equal(t, "", chatModelOf(t, c3, sid3).Account)
}

func TestFallbackAGYPaidCreditsToggle(t *testing.T) {
	setupAGY := func(t *testing.T, agy7Err error) (*coordinator, string) {
		t.Helper()
		blocks := []config.FallbackBlock{
			useBlock(config.TypeAGYCLI, "", "gemini-4-neon-high"),
			useBlock(config.TypeAGYCLI, "agy-7", "gemini-4-neon-high"),
		}
		c, sid := fallbackCoordinator(t, blocks, map[string]float64{}, nil)
		cfg := c.cfg.Config()
		cfg.Providers.Set(string(config.TypeAGYCLI), config.ProviderConfig{
			ID:     string(config.TypeAGYCLI),
			Name:   string(config.TypeAGYCLI),
			Type:   config.TypeAGYCLI,
			Models: []catwalk.Model{{ID: "gemini-4-neon-high", Name: "Gemini 4 Neon (High)"}},
		})
		cfg.Options.Accounts = append(cfg.Options.Accounts, config.Account{ID: "agy-7", Kind: config.TypeAGYCLI, Name: "fluteandfriends"})
		setChatModel(t, c, sid, config.SelectedModel{
			Provider: string(config.TypeAGYCLI),
			Model:    "gemini-4-neon-high",
		})
		t.Cleanup(cliagent.SetLimitFetchersForTest(map[catwalk.Type]func(context.Context) ([]cliagent.Limit, error){
			config.TypeAGYCLI: func(ctx context.Context) ([]cliagent.Limit, error) {
				if cliagent.LimitAccount(ctx) == "agy-7" {
					return nil, agy7Err
				}
				return []cliagent.Limit{{Name: "5h", Used: 100, ResetsAt: time.Now().Add(time.Hour), Model: "Gemini"}}, nil
			},
		}))
		cliagent.StoreAccountLimits(config.TypeAGYCLI, "", []cliagent.Limit{{Name: "5h", Used: 100, ResetsAt: time.Now().Add(time.Hour), Model: "Gemini"}}, -1)
		return c, sid
	}

	// Default (paid credits allowed): switches to the no-limits AGY account.
	c, sid := setupAGY(t, cliagent.ErrAGYNoLimits)
	require.True(t, c.fallbackOnOut(t.Context(), sid, errOut))
	require.Equal(t, "agy-7", chatModelOf(t, c, sid).Account)

	// Per-run override off (Bug Bench default): skips the paid-credits AGY account.
	off := false
	c2, sid2 := setupAGY(t, cliagent.ErrAGYNoLimits)
	c2.cfg.Config().Options.FallbackUseCredits = &off
	c2.fallbackOnOut(t.Context(), sid2, errOut)
	require.Equal(t, "", chatModelOf(t, c2, sid2).Account)

	// Global FallbackOrder toggle off (Crush Settings): skips it too.
	c3, sid3 := setupAGY(t, cliagent.ErrAGYNoLimits)
	c3.cfg.Config().Options.Fallback.UseCredits = &off
	c3.fallbackOnOut(t.Context(), sid3, errOut)
	require.Equal(t, "", chatModelOf(t, c3, sid3).Account)

	// Real usage-read failure (not ErrAGYNoLimits): still skipped even with credits on.
	c4, sid4 := setupAGY(t, errors.New("network timeout"))
	c4.fallbackOnOut(t.Context(), sid4, errOut)
	require.Equal(t, "", chatModelOf(t, c4, sid4).Account)
}
