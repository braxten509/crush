package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"charm.land/fantasy"

	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/stretchr/testify/require"
)

func testCLIHandoff(t *testing.T, history []message.Message, link cliagent.Link, prompt string) (string, string) {
	t.Helper()
	h := providerHandoff{history: history, dataDir: t.TempDir(), sessionID: "sample", budget: handoffTokens * 4}
	text, resume, err := h.forCLI(link, prompt)
	require.NoError(t, err)
	return text, resume
}

func TestCLIHandoff(t *testing.T) {
	msg := func(id string, role message.MessageRole, text string) message.Message {
		return message.Message{ID: id, Role: role, Provider: "codex-cli", Model: "gpt", Parts: []message.ContentPart{message.TextContent{Text: text}}}
	}
	history := []message.Message{
		msg("1", message.User, "remember PINEAPPLE"),
		msg("2", message.Assistant, "ok"),
		msg("3", message.User, "what now"),
		msg("4", message.Assistant, "codex answer"),
	}

	// New session: everything is handed over, nothing resumed.
	prompt, resume := testCLIHandoff(t, history, cliagent.Link{}, "next")
	require.Empty(t, resume)
	require.Contains(t, prompt, "PINEAPPLE")
	require.Contains(t, prompt, "codex answer")
	require.True(t, len(prompt) > len("next") && prompt[len(prompt)-4:] == "next")

	// Resumed session that saw up to message 2: only 3 and 4 are new.
	prompt, resume = testCLIHandoff(t, history, cliagent.Link{Native: "n1", Through: "2"}, "next")
	require.Equal(t, "n1", resume)
	require.NotContains(t, prompt, "PINEAPPLE")
	require.Contains(t, prompt, "codex answer")

	// Resumed session that is up to date: just the prompt.
	prompt, resume = testCLIHandoff(t, history, cliagent.Link{Native: "n1", Through: "4"}, "next")
	require.Equal(t, "n1", resume)
	require.Equal(t, "next", prompt)

	// Its last-seen message was summarized away: start over with everything.
	_, resume = testCLIHandoff(t, history, cliagent.Link{Native: "n1", Through: "gone"}, "next")
	require.Empty(t, resume)
}

func TestCLIHandoff_ErrorFinish(t *testing.T) {
	errMsg := message.Message{
		ID:       "2",
		Role:     message.Assistant,
		Provider: "opencode-cli",
		Model:    "glm-5.3-flash",
	}
	errMsg.AddFinish(message.FinishReasonError, "Provider Error", "model access is disabled")

	history := []message.Message{
		{ID: "1", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "run"}}},
		errMsg,
		{ID: "3", Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "continue"}}},
	}

	prompt, _ := testCLIHandoff(t, history, cliagent.Link{}, "next")
	require.Contains(t, prompt, "model access is disabled")
}

func TestCLISteer(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)

	var steps int
	s := &cliSteps{running: toolRunningForSteer(), ctx: t.Context(), a: sa, sessionID: sess.ID, sc: fantasy.AgentStreamCall{
		PrepareStep: func(ctx context.Context, _ fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
			return ctx, fantasy.PrepareStepResult{}, nil
		},
		OnStepFinish: func(fantasy.StepResult) error { steps++; return nil },
	}}
	require.NoError(t, s.begin())
	sa.steering.Set(sess.ID, s)

	// Queued prompts go to the CLI together, and show up in the chat as
	// their own step boundary once it takes them in.
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "one"})
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "two"})
	require.Equal(t, midTurnNote+"one\n\ntwo", s.steer())
	require.Empty(t, s.steer())
	// They stay listed as queued until the CLI takes them in.
	require.Equal(t, []string{"one", "two"}, sa.QueuedPromptsList(sess.ID))
	require.NoError(t, s.handle(cliagent.Event{Type: cliagent.EventUserMessage, Text: midTurnNote + "one\n\ntwo"}))
	require.Zero(t, sa.QueuedPrompts(sess.ID))
	require.Equal(t, 1, steps)
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Equal(t, "two", msgs[1].Content().String())

	// A prompt the CLI never took in goes back to the front of the queue.
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "three"})
	require.Equal(t, midTurnNote+"three", s.steer())
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "four"})
	s.returnUnsteered()
	require.Equal(t, []string{"three", "four"}, sa.QueuedPromptsList(sess.ID))

	// Unless the turn was canceled.
	require.Equal(t, midTurnNote+"three\n\nfour", s.steer())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.ctx = ctx
	s.returnUnsteered()
	require.Zero(t, sa.QueuedPrompts(sess.ID))

	// Clearing the queue hides a handed-over prompt and doesn't requeue it.
	s.ctx = t.Context()
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "five"})
	require.Equal(t, midTurnNote+"five", s.steer())
	sa.clearQueueAndNotify(sess.ID)
	require.Zero(t, sa.QueuedPrompts(sess.ID))
	s.returnUnsteered()
	require.Zero(t, sa.QueuedPrompts(sess.ID))
}

// AGY and OpenCode confirm a steered prompt from their steering goroutine
// while the read loop handles the CLI's own events; run with -race.
func TestCLIStepsHandleIsSerialized(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "session")
	require.NoError(t, err)
	s := &cliSteps{running: toolRunningForSteer(), ctx: t.Context(), a: sa, sessionID: sess.ID, sc: fantasy.AgentStreamCall{
		PrepareStep: func(ctx context.Context, _ fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
			return ctx, fantasy.PrepareStepResult{}, nil
		},
		OnStepFinish: func(fantasy.StepResult) error { return nil },
		OnTextDelta:  func(string, string) error { return nil },
	}}
	require.NoError(t, s.begin())
	for range 10 {
		sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: "queued"})
		text := s.steer()
		require.NotEmpty(t, text)
		var wait sync.WaitGroup
		wait.Go(func() { _ = s.handle(cliagent.Event{Type: cliagent.EventUserMessage, Text: text}) })
		wait.Go(func() { _ = s.handle(cliagent.Event{Type: cliagent.EventText, Text: "x"}) })
		wait.Wait()
	}
}

func TestCLISteerPreservesQueuedImages(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages}).(*sessionAgent)
	s := &cliSteps{running: toolRunningForSteer(), ctx: t.Context(), a: sa, sessionID: "images"}
	imageCall := SessionAgentCall{SessionID: "images", Prompt: "look", Attachments: []message.Attachment{{MimeType: "image/png", Content: []byte("image bytes")}}}
	sa.enqueueCall(SessionAgentCall{SessionID: "images", Prompt: "before"})
	sa.enqueueCall(imageCall)
	sa.enqueueCall(SessionAgentCall{SessionID: "images", Prompt: "after"})
	require.Empty(t, s.steer(), "a text-only driver must preserve the complete image batch")
	require.Empty(t, s.steer())
	require.Equal(t, []string{"before", "look", "after"}, sa.QueuedPromptsList("images"))
	queued, _ := sa.drainQueueForStep("images")
	// Enqueue stamps internal ordering metadata; user input stays unchanged.
	original := queued[1]
	original.queueOrder = 0
	require.Equal(t, imageCall, original)
}

func TestCLICompactionAfterTools(t *testing.T) {
	t.Parallel()
	var statuses []bool
	var steps int
	s := &cliSteps{
		running: toolRunningForSteer(),
		ctx:     t.Context(), open: true, tools: 1,
		onCompacting: func(active bool) error { statuses = append(statuses, active); return nil },
		sc: fantasy.AgentStreamCall{
			PrepareStep: func(ctx context.Context, _ fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
				return ctx, fantasy.PrepareStepResult{}, nil
			},
			OnStepFinish:     func(fantasy.StepResult) error { steps++; return nil },
			OnReasoningStart: func(string, fantasy.ReasoningContent) error { return nil },
		},
	}
	require.NoError(t, s.handle(cliagent.Event{Type: cliagent.EventCompacting, Compacting: true}))
	require.Equal(t, 1, steps, "compaction must start a visible step after tools")
	require.Zero(t, s.tools)
	require.Equal(t, []bool{true}, statuses)
	require.NoError(t, s.handle(cliagent.Event{Type: cliagent.EventCompacting, Compacting: true}))
	require.Equal(t, []bool{true}, statuses, "duplicate statuses should be ignored")
	require.NoError(t, s.handle(cliagent.Event{Type: cliagent.EventReasoning, Text: "Continuing"}))
	require.Equal(t, []bool{true, false}, statuses, "normal output must clear compaction even without an end event")
}

func TestCLISteerImagesWithoutBlockingFollowingText(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages}).(*sessionAgent)
	s := &cliSteps{running: toolRunningForSteer(), ctx: t.Context(), a: sa, sessionID: "image-steering"}
	image := message.Attachment{MimeType: "image/png", FileName: "screen.png", Content: []byte("image bytes")}
	sa.enqueueCall(SessionAgentCall{SessionID: s.sessionID, Prompt: "look at this", Attachments: []message.Attachment{image}})
	sa.enqueueCall(SessionAgentCall{SessionID: s.sessionID, Prompt: "also check the model"})
	text, images := s.steerWithImages()
	require.Equal(t, midTurnNote+"look at this\n\nalso check the model", text)
	require.Equal(t, []message.Attachment{image}, images)
	// A failed or unacknowledged delivery must still restore both complete requests in order.
	s.returnUnsteered()
	queued, _ := sa.drainQueueForStep(s.sessionID)
	require.Len(t, queued, 2)
	require.Equal(t, image, queued[0].Attachments[0])
	require.Equal(t, "also check the model", queued[1].Prompt)
}

// A message sent mid-work reaches the CLI with a note to keep working, so
// the model does not answer it and end the turn, while the chat shows only
// the user's own words.
func TestCLISteeredPromptKeepsAgentWorking(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "mid-turn")
	require.NoError(t, err)
	s := &cliSteps{running: toolRunningForSteer(), ctx: t.Context(), a: sa, sessionID: sess.ID, sc: fantasy.AgentStreamCall{
		PrepareStep: func(ctx context.Context, _ fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
			return ctx, fantasy.PrepareStepResult{}, nil
		},
		OnStepFinish: func(fantasy.StepResult) error { return nil },
	}}
	require.NoError(t, s.begin())

	const question = "Will other users be able to use it?"
	sa.enqueueCall(SessionAgentCall{SessionID: sess.ID, Prompt: question})
	text := s.steer()
	require.Equal(t, midTurnNote+question, text)

	require.NoError(t, s.handle(cliagent.Event{Type: cliagent.EventUserMessage, Text: text}))
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, question, msgs[0].Content().String())
}

// Summarizing a chat when no CLI process is parked must still pass Crush's
// tracking environment and instructions so the kept process works normally
// on every following turn.
func TestCLISummarizePassesTrackingEnvAndInstructions(t *testing.T) {
	binDir := t.TempDir()
	capture := filepath.Join(binDir, "capture.txt")
	script := `#!/bin/sh
{
	printf 'TASKS_DIR=%s\n' "$CRUSH_TASKS_DIR"
	printf 'SESSION_ID=%s\n' "$CRUSH_SESSION_ID"
	for arg in "$@"; do
		printf 'ARG=%s\n' "$arg"
	done
} > "` + capture + `"
read -r _
while read -r _; do
	echo '{"type":"system","subtype":"init","session_id":"s1"}'
	echo '{"type":"assistant","message":{"content":[{"type":"text","text":"summary"}]}}'
	echo '{"type":"result","subtype":"success","result":"summary"}'
done
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	env := testEnv(t)
	h := registerTestHub(t)
	h.c = &coordinator{cfg: config.NewTestStore(&config.Config{Providers: csync.NewMap[string, config.ProviderConfig]()})}
	sa := NewSessionAgent(SessionAgentOptions{Sessions: env.sessions, Messages: env.messages, Tasks: h}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "summary")
	require.NoError(t, err)
	t.Cleanup(func() { _ = cliagent.CloseForLock(sess.ID) })

	provider := cliagent.NewProvider(config.TypeClaudeCode, t.TempDir(), t.TempDir(), env.permissions, nil, "", false, "", false)
	lm, err := provider.LanguageModel(t.Context(), "opus")
	require.NoError(t, err)
	model := lm.(*cliagent.Model)

	first, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "hello"}},
	})
	require.NoError(t, err)
	require.NoError(t, model.Links.Set(sess.ID, config.TypeClaudeCode, cliagent.Link{Native: "s1", Through: first.ID}))

	summary, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role:             message.Assistant,
		Model:            "opus",
		Provider:         string(config.TypeClaudeCode),
		IsSummaryMessage: true,
	})
	require.NoError(t, err)

	resp, err := sa.cliSummarize(t.Context(), model, sess.ID, "", []message.Message{first}, "summarize", &summary)
	require.NoError(t, err)
	require.NotNil(t, resp)

	got, err := os.ReadFile(capture)
	require.NoError(t, err)
	lines := strings.Split(string(got), "\n")
	require.Contains(t, lines, "TASKS_DIR="+h.dir)
	require.Contains(t, lines, "SESSION_ID="+sess.ID)
	idx := -1
	for i, line := range lines {
		if line == "ARG=--append-system-prompt" {
			idx = i
			break
		}
	}
	require.GreaterOrEqual(t, idx, 0, "summary process must receive Crush instructions")
	require.Less(t, idx+1, len(lines))
	require.True(t, strings.HasPrefix(lines[idx+1], "ARG=") && len(lines[idx+1]) > len("ARG="))
}
