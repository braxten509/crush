package noninteractive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/stretchr/testify/require"
)

// fakeBackend applies model changes like the real backends do, so tests
// can check each chat's model and the helper model afterwards.
type fakeBackend struct {
	cfg        *config.Config
	chats      map[string]config.SelectedModel // Each chat's own model.
	helper     config.SelectedModel
	prepareErr error
	resolveErr error
	sessionID  string
	streamed   string
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		sessionID: "sess",
		chats:     map[string]config.SelectedModel{"sess": {Provider: "openai", Model: "gpt-4o"}},
		cfg: &config.Config{
			Providers: csync.NewMapFrom(map[string]config.ProviderConfig{
				"openai": {ID: "openai", Models: []catwalk.Model{
					{ID: "gpt-4o"},
					{ID: "o3", Reasoning: catwalk.Reasoning{
						Thinking:     catwalk.ThinkingToggleable,
						EffortLevels: catwalk.NewEffortLevels("low", "high"),
					}},
				}},
				"anthropic": {ID: "anthropic", Models: []catwalk.Model{
					{ID: "claude-x", Reasoning: catwalk.Reasoning{
						Thinking:     catwalk.ThinkingToggleable,
						EffortLevels: catwalk.NewEffortLevels("high"),
					}},
					{ID: "claude-small"},
				}},
			}),
		},
	}
}

func (f *fakeBackend) Config(context.Context) (*config.Config, error) {
	return f.cfg, nil
}

func (f *fakeBackend) ChatModel(_ context.Context, sessionID string) (config.SelectedModel, bool, error) {
	m, ok := f.chats[sessionID]
	return m, ok, nil
}

func (f *fakeBackend) SetChatModel(_ context.Context, sessionID string, m config.SelectedModel) error {
	f.chats[sessionID] = m
	return nil
}

func (f *fakeBackend) SetHelperModel(_ context.Context, m config.SelectedModel) error {
	f.helper = m
	return nil
}

func (f *fakeBackend) UpdateAgent(context.Context) error {
	return nil
}

func (f *fakeBackend) Prepare(context.Context) error {
	return f.prepareErr
}

func (f *fakeBackend) ResolveSession(context.Context, string, bool) (string, error) {
	if f.resolveErr != nil {
		return "", f.resolveErr
	}
	return f.sessionID, nil
}

func (f *fakeBackend) Stream(_ context.Context, out *Output, _, _ string) error {
	defer out.Finish()
	_, err := fmt.Fprint(out.Stdout, f.streamed)
	return err
}

// fakeSpinner counts starts and stops.
type fakeSpinner struct{ starts, stops int }

func (s *fakeSpinner) Start() { s.starts++ }
func (s *fakeSpinner) Stop()  { s.stops++ }

func quietTerminal(out *bytes.Buffer) Terminal {
	return Terminal{Stdout: out, HideSpinner: true}
}

func TestRun_NewSessionStreamsAndEndsWithNewline(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	b.streamed = "hello"
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, "hello\n", out.String())
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "gpt-4o"}, b.chats["sess"])
	require.Zero(t, b.helper)
}

// TestRun_ModelOverrideIsSavedOnTheChat: --model is saved on the run's own
// chat; no folder-wide model and no helper model is written.
func TestRun_ModelOverrideIsSavedOnTheChat(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", Model: "Anthropic/CLAUDE-X"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "anthropic", Model: "claude-x"}, b.chats["sess"])
	require.Zero(t, b.helper)
}

func TestRun_OverrideErrorIsWrapped(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", Model: "nope"}, quietTerminal(&out))
	require.Error(t, err)
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "gpt-4o"}, b.chats["sess"])
	require.Empty(t, out.String())
}

func TestRun_EffortAppliesToTheModelOverride(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", Model: "o3", ReasoningEffort: "high"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "o3", ReasoningEffort: "high"}, b.chats["sess"])
}

// TestRun_ContinueAppliesEffortToTheChatsModel: a continued chat keeps the
// model it owns; the effort is applied to that one.
func TestRun_ContinueAppliesEffortToTheChatsModel(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	b.chats["sess"] = config.SelectedModel{Provider: "anthropic", Model: "claude-x"}
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", ContinueSessionID: "sess", ReasoningEffort: "high"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, config.SelectedModel{Provider: "anthropic", Model: "claude-x", ReasoningEffort: "high"}, b.chats["sess"])
}

// TestRun_HelperModelIsForThisRunOnly: --small-model sets the helper model
// for this run; the chat keeps its own model.
func TestRun_HelperModelIsForThisRunOnly(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", UseLast: true, HelperModel: "gpt-4o"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, "openai", b.helper.Provider)
	require.Equal(t, "gpt-4o", b.helper.Model)
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "gpt-4o"}, b.chats["sess"])
}

func TestRun_InvalidEffortFails(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", ReasoningEffort: "high"}, quietTerminal(&out))
	require.Error(t, err)
	require.Equal(t, config.SelectedModel{Provider: "openai", Model: "gpt-4o"}, b.chats["sess"])
}

func TestRun_NoChatModelForTuning(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	delete(b.chats, "sess")
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", Fast: true}, quietTerminal(&out))
	require.Error(t, err)
	require.NotContains(t, b.chats, "sess")
}

func TestRun_PrepareAndResolveErrorsAreReturnedAsIs(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	b.prepareErr = errors.New("agent not ready: boom")
	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi"}, quietTerminal(&out))
	require.ErrorIs(t, err, b.prepareErr)
	require.Empty(t, out.String())

	b = newFakeBackend()
	b.resolveErr = errors.New("failed to resolve session: nope")
	err = Run(t.Context(), b, Options{Prompt: "hi", UseLast: true}, quietTerminal(&out))
	require.ErrorIs(t, err, b.resolveErr)
}

func TestOutput_StopSpinnerIsIdempotentAndHonoursHide(t *testing.T) {
	t.Parallel()

	s := &fakeSpinner{}
	o := &Output{spinner: s}
	o.StopSpinner()
	o.StopSpinner()
	require.Equal(t, 1, s.stops)

	hidden := &fakeSpinner{}
	o = &Output{spinner: hidden, hideSpinner: true}
	o.StopSpinner()
	require.Zero(t, hidden.stops)

	var nilOutput *Output
	nilOutput.StopSpinner()
}

func TestOutput_SpinnerOnlyOnTerminal(t *testing.T) {
	t.Parallel()

	// Test stderr is not a terminal, so no spinner is built.
	built := false
	var out bytes.Buffer
	o := newOutput(t.Context(), func() {}, Terminal{
		Stdout: &out,
		NewSpinner: func(context.Context, context.CancelFunc) Spinner {
			built = true
			return &fakeSpinner{}
		},
	})
	require.False(t, built)
	o.Finish()
	require.Equal(t, "\n", out.String())
}

func TestRun_AccountFlagResolvesAndRejectsUnknown(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CRUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".codex"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte("{}"), 0o600))
	require.NoError(t, os.MkdirAll(config.AccountDir("codex-2"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(config.AccountDir("codex-2"), "auth.json"), []byte("{}"), 0o600))

	b := newFakeBackend()
	b.cfg.Options = &config.Options{
		Accounts:        []config.Account{{ID: "codex-2", Kind: config.TypeCodexCLI, Name: "Alt"}},
		OwnAccountNames: map[string]string{string(config.TypeCodexCLI): "Main"},
	}
	b.cfg.Providers.Set("codex-cli", config.ProviderConfig{
		ID: "codex-cli", Name: "Codex", Type: config.TypeCodexCLI,
		Models: []catwalk.Model{{ID: "gpt-6.2-astra", Name: "GPT-6.2-Astra"}},
	})

	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "hi", Model: "codex-cli/gpt-6.2-astra", Account: "Alt"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, "codex-2", b.chats["sess"].Account)

	err = Run(t.Context(), b, Options{Prompt: "hi", Model: "codex-cli/gpt-6.2-astra", Account: "default"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, "", b.chats["sess"].Account)

	err = Run(t.Context(), b, Options{Prompt: "hi", Model: "codex-cli/gpt-6.2-astra", Account: "missing"}, quietTerminal(&out))
	require.ErrorContains(t, err, `no Codex account called "missing"`)
}

// TestRun_ResumeKeepsSwitchedAccount checks that resuming a session with --model
// on the same provider keeps the account fallback switched it to, unless
// --account explicitly overrides it.
func TestRun_ResumeKeepsSwitchedAccount(t *testing.T) {
	t.Parallel()

	b := newFakeBackend()
	b.cfg.Providers.Set("codex-cli", config.ProviderConfig{
		ID: "codex-cli", Name: "Codex", Type: config.TypeCodexCLI,
		Models: []catwalk.Model{{ID: "gpt-6.2-sol", Name: "GPT-6.2-Sol"}},
	})
	b.chats["sess"] = config.SelectedModel{Provider: "codex-cli", Model: "gpt-6.2-sol", Account: "codex-2"}

	var out bytes.Buffer
	err := Run(t.Context(), b, Options{Prompt: "wrap up", ContinueSessionID: "sess", Model: "codex-cli/gpt-6.2-sol"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, "codex-2", b.chats["sess"].Account)

	// Switching to a different provider starts on that provider's own login.
	err = Run(t.Context(), b, Options{Prompt: "other", ContinueSessionID: "sess", Model: "anthropic/claude-x"}, quietTerminal(&out))
	require.NoError(t, err)
	require.Equal(t, "", b.chats["sess"].Account)
}
