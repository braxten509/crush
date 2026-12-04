package agent

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/question"
	"github.com/stretchr/testify/require"
)

// AGY formerly printed this tool call without opening the form. Submit by
// choice ID so a restyle of the form has no effect on the check.
func TestAGYQuestionReturnsSelectedChoiceToChat(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	prompts := make(chan string, 1)
	c := sessionRunTestCoordinator(t, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
		prompts <- call.Prompt
		return fakeSessionReply(call, "ok"), nil
	})
	c.questions, c.interactive = question.NewService(), true
	sess, err := c.sessions.Create(ctx, "AGY questions")
	require.NoError(t, err)
	forms := c.questions.Subscribe(ctx)
	steps := cliSteps{
		sessionID: sess.ID, m: &cliagent.Model{Kind: config.TypeAGYCLI},
		a:  &sessionAgent{tasks: c.tasks},
		sc: fantasy.AgentStreamCall{OnToolCall: func(fantasy.ToolCallContent) error { return nil }},
	}
	input := `{"questions":[{"question":"How should we handle Clippy across our 5 Rust crates?","options":["(Recommended) Fix the real warnings, allow the FFI-noisy lints in Cargo.toml, and turn on Clippy in STRUCTURE.md for all 5 crates","Fix the warnings in the 4 PC crates only (65 warnings) and turn on a faster PC-only Clippy check in STRUCTURE.md","Fix every single Clippy warning across all 5 crates without allowing any lints, and turn on Clippy in STRUCTURE.md","Leave Clippy out of the before-commit hook for now (keep commits fast with rustfmt + structure checks)"],"is_multi_select":false}]}`
	require.NoError(t, steps.handle(cliagent.Event{Type: cliagent.EventToolCall, Name: "Run ask_question", ID: "native-call", Input: input}))
	select {
	case event := <-forms:
		form := event.Payload
		require.Equal(t, sess.ID, form.SessionID)
		require.Len(t, form.Questions, 1)
		q := form.Questions[0]
		require.Equal(t, question.TypeSingleChoice, q.Type)
		require.Len(t, q.Choices, 4)
		pick := q.Choices[2]
		require.True(t, c.questions.AnswerRequest(form.ID, sess.ID, []question.Answer{{QuestionID: q.ID, SelectedIDs: []string{pick.ID}}}))
		select {
		case prompt := <-prompts:
			require.Contains(t, prompt, pick.Label)
		case <-ctx.Done():
			t.Fatal("the answer never reached the chat")
		}
	case <-ctx.Done():
		t.Fatal("the question form never opened")
	}
}
