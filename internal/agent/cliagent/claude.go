package cliagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/secretguard"
)

// Claude Code's stream-json protocol, as used by its Agent SDKs: Messages
// API stream events wrapped in session events, plus control requests for
// tool permissions. See `claude --help` (--input-format/--output-format).
type claudeLine struct {
	ClaudeCodeVersion string                 `json:"claude_code_version"`
	Type              string                 `json:"type"`
	Subtype           string                 `json:"subtype"`
	Status            string                 `json:"status"`
	SessionID         string                 `json:"session_id"`
	Usage             *claudeUsage           `json:"usage"`
	Event             *claudeEvent           `json:"event"`
	Message           *claudeMessage         `json:"message"`
	RequestID         string                 `json:"request_id"`
	Response          json.RawMessage        `json:"response"`
	Request           *claudeRequest         `json:"request"`
	IsError           bool                   `json:"is_error"`
	Result            string                 `json:"result"`
	Errors            []string               `json:"errors"`
	Origin            *struct{ Kind string } `json:"origin"`
	IsReplay          bool                   `json:"isReplay"`
	// UUID is Claude's own ID for the line, recorded as a marker on
	// assistant lines and on user lines with tool results.
	UUID string `json:"uuid"`
	// Indexes into Message.Content, supplied by Claude Code for user-facing
	// narration carried in thinking blocks. Unlisted blocks are reasoning.
	NarrationBlockIndexes []int `json:"narration_block_indexes"`
	// Set on lines from a sub-agent Claude runs itself.
	ParentToolUseID string `json:"parent_tool_use_id"`
	// task_started: the tool call a foreground task runs for.
	ToolUseID string `json:"tool_use_id"`
	// task_started and task_notification (the task ended): which task.
	TaskID         string `json:"task_id"`
	IsBackgrounded bool   `json:"is_backgrounded"`
	// task_started: what kind of task, such as local_agent or local_bash.
	TaskType string `json:"task_type"`
	// On a tool result: set when the command went on in the background.
	ToolUseResult json.RawMessage `json:"tool_use_result"`
}

type claudeEvent struct {
	Type         string `json:"type"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	} `json:"delta"`
	Usage   *claudeUsage   `json:"usage"`
	Message *claudeMessage `json:"message"`
}

type claudeMessage struct {
	Content json.RawMessage `json:"content"`
	Usage   *claudeUsage    `json:"usage"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

type claudeRequest struct {
	Subtype   string          `json:"subtype"`
	ToolName  string          `json:"tool_name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
}

type claudeUsage struct {
	InputTokens   int64 `json:"input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
}

// claudeIdle is how long a finished session's Claude process stays open for
// the next prompt.
var claudeIdle = 15 * time.Minute

// claudeKey is what a live Claude process was started with; a turn that
// needs anything else starts a new one.
type claudeKey struct {
	dir, model, effort, account string
	bypass, fast                bool
	ultracode                   bool
	noMCP                       bool
	// env is the extra process environment ([Turn.Env]); a kept process
	// started without a chat's tracking variables must not be reused.
	env string
	// hasInstructions is whether [Turn.Instructions] was passed at startup.
	hasInstructions bool
	// stall is [Turn.StallRetry]; a process started with another keeps
	// the old limit, so a change starts a new one.
	stall time.Duration
	// background is [Turn.AutoBackground]; it reaches the process as
	// environment, so a change starts a new one, but only once the old
	// one has no task running (see [keptBackground]).
	background time.Duration
}

// claudeLive is a Claude process kept open between the turns of one Crush
// session, as the interactive CLI does, so follow-ups skip its startup
// (settings, hooks, MCP servers).
type claudeLive struct {
	liveProc[claudeKey]
	native  string
	pending [][]byte // a reply Claude started between turns, unread
	// Tasks Claude has started and not reported ended, by task ID, true
	// for helpers (sub-agents). Exiting would stop the background ones and
	// lose their results.
	tasksMu sync.Mutex
	tasks   map[string]bool
	// hold keeps a headless run open while helpers work; nil without one.
	hold *helperHold
}

// helperHold is a headless run kept open for a session's helpers.
type helperHold struct {
	once    sync.Once
	release func()
	done    chan struct{}
}

func (h *helperHold) end() {
	h.once.Do(func() {
		close(h.done)
		h.release()
	})
}

// helperReplyGrace is how long a hold outlasts the last helper when Claude
// does not start a reply to its results.
var helperReplyGrace = 30 * time.Second

// isHelperTask reports whether a task_type is one of Claude's own helpers
// (local_agent, remote_agent), not a command it moved to the background.
func isHelperTask(taskType string) bool {
	return strings.HasSuffix(taskType, "_agent")
}

// track notes the tasks a line starts or ends.
func (l *claudeLive) track(line claudeLine) {
	if line.Type != "system" || line.TaskID == "" {
		return
	}
	l.tasksMu.Lock()
	defer l.tasksMu.Unlock()
	switch line.Subtype {
	case "task_started":
		if l.tasks == nil {
			l.tasks = map[string]bool{}
		}
		l.tasks[line.TaskID] = isHelperTask(line.TaskType)
	case "task_notification":
		delete(l.tasks, line.TaskID)
		if h := l.hold; h != nil && !l.helpersBusyLocked() {
			// Claude normally replies to the results at once, which hands
			// the hold to that reply's turn; this lets go if it does not.
			time.AfterFunc(helperReplyGrace, func() { l.letGo(h) })
		}
	}
}

// busy reports whether a task Claude started is still running.
func (l *claudeLive) busy() bool {
	l.tasksMu.Lock()
	defer l.tasksMu.Unlock()
	return len(l.tasks) > 0
}

// helpersBusyLocked reports whether a helper is still working; l.tasksMu
// must be held.
func (l *claudeLive) helpersBusyLocked() bool {
	for _, helper := range l.tasks {
		if helper {
			return true
		}
	}
	return false
}

// holdRun keeps a headless run on sessionID open while helpers Claude
// started are working (see [OnHelpersRunning]). The hold ends when the next
// turn takes the process, when the process ends, or a while after the last
// helper with no reply.
func (l *claudeLive) holdRun(sessionID string) {
	l.tasksMu.Lock()
	if l.hold != nil || !l.helpersBusyLocked() {
		l.tasksMu.Unlock()
		return
	}
	h := &helperHold{release: holdForHelpers(sessionID), done: make(chan struct{})}
	l.hold = h
	l.tasksMu.Unlock()
	quit, ended := l.p.quit, l.ended
	go func() {
		select {
		case <-quit:
		case <-ended:
		case <-h.done:
			return
		}
		l.letGo(h)
	}()
}

// letGo ends hold h, or the current hold when h is nil.
func (l *claudeLive) letGo(h *helperHold) {
	l.tasksMu.Lock()
	if h == nil {
		h = l.hold
	}
	if h != nil && l.hold == h {
		l.hold = nil
	}
	l.tasksMu.Unlock()
	if h != nil {
		h.end()
	}
}

type claudeTurn struct {
	p *proc
	// ctrlB is set by a Ctrl+B that may have come before Claude started
	// the command; the command is backgrounded once it does.
	ctrlB atomic.Bool
}

func (l *claudeLive) resumeID() string { return l.native }

// claudeSessions holds the live processes, one per Crush session.
var claudeSessions = newLivePool[claudeKey, *claudeLive]()

// keepClaude parks a process after a finished turn until the session's next
// prompt, or closes it after [claudeIdle] with no task running.
func keepClaude(sessionID string, l *claudeLive) {
	// Claude replies on its own when a background task finishes. The reply
	// is left unread for a Crush turn to show (OnUnprompted); the status
	// lines before it are dropped.
	claudeSessions.keep(sessionID, l, func(raw []byte) bool {
		var line claudeLine
		if json.Unmarshal(raw, &line) != nil {
			return false
		}
		l.track(line)
		if line.Type == "system" && line.Subtype == "init" {
			l.pending = [][]byte{raw}
			go notifyUnprompted(sessionID)
			return true
		}
		return false
	}, l.busy, func() { l.holdRun(sessionID) })
}

func startClaude(m *Model, t Turn, key claudeKey) (*claudeLive, error) {
	args := []string{
		"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages", "--permission-prompt-tool", "stdio",
		// Crush's Claude processes are headless. Override the user's Chrome
		// integration opt-in so background agents never open browser tabs.
		"--no-chrome",
		// Echoes each user message as the model takes it in, which is how
		// steered messages are confirmed.
		"--replay-user-messages",
		// Newer models omit thinking text unless asked for summaries,
		// which the busy status shows a line of. The chat still hides it.
		"--thinking-display", "summarized",
		"--model", m.ID,
	}
	if key.effort != "" {
		args = append(args, "--effort", key.effort)
	}
	// Claude Code has no flags for these; headless runs opt in through
	// settings. Its hooks from other settings files still run beside
	// Crush's secrets guard.
	settings := map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": "*",
		"hooks":   []any{map[string]any{"type": "command", "command": secretguard.HookCommand(), "timeout": 10}},
	}}}}
	if key.fast {
		settings["fastMode"] = true
	}
	if key.ultracode {
		settings["ultracode"] = true
	}
	b, _ := json.Marshal(settings)
	args = append(args, "--settings", string(b))
	if t.Fork != nil {
		args = append(args, claudeForkArgs(*t.Fork)...)
	} else if t.Resume != "" {
		args = append(args, "--resume", t.Resume)
	} else if t.NewSession != "" {
		args = append(args, "--session-id", t.NewSession)
	}
	if m.Guarded && !t.NoTools {
		// Edits need no approval under Crush's YOLO rules either; commands
		// still come to Crush to be checked.
		args = append(args, "--permission-mode", "acceptEdits")
	}
	if key.bypass {
		// Crush would approve every call anyway. Asking also changes how
		// Claude works: it splits jobs into more tool calls, each costing a
		// model round.
		args = append(args, "--permission-mode", "bypassPermissions")
	}
	// Wait for MCP servers before the first request, as `claude -p` with a
	// prompt argument does. Streamed input doesn't by default, so the first
	// prompt can't use their tools and their late arrival adds thousands of
	// tokens to the turn.
	env := append([]string{"MCP_CONNECTION_NONBLOCKING=0"}, t.Env...)
	if t.Instructions != "" {
		args = append(args, "--append-system-prompt", t.Instructions)
	}
	if key.noMCP && !t.NoTools {
		// No --mcp-config with it: no MCP servers at all. The env var keeps
		// the claude.ai connectors off too.
		args = append(args, "--strict-mcp-config")
		env = append(env, "ENABLE_CLAUDEAI_MCP_SERVERS=false")
	}
	if !t.NoTools {
		// Main agents ask the user through `crush ask` and sub-agents
		// through their report; Claude's own question tool reaches no one.
		args = append(args, "--disallowedTools=AskUserQuestion")
	}
	if t.NoTools {
		args = append(args, "--tools", "", "--no-session-persistence", "--strict-mcp-config", "--safe-mode")
		if t.System != "" {
			args = append(args, "--system-prompt", t.System)
		}
		env = nil
	}
	// The account's own folder, kept for one-shot requests too.
	env = append(env, config.AccountEnv(m.Kind, m.Account)...)
	// Disable native memory only in Crush's child process, including helpers.
	// Crush supplies the shared memory index and rules through Instructions.
	env = append(env, "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1", "CLAUDE_CODE_DISABLE_ORG_MEMORY=1")
	env = append(env, "CLAUDE_CODE_DISABLE_CLAUDE_MDS=1")
	// Claude leaves its to-do list out for newer models unless asked; Crush
	// shows it as the chat's to-do list. TodoWrite, which sends the whole
	// list each time, rather than the step-by-step Task tools.
	env = append(env, "CLAUDE_CODE_ENABLE_TODO_TOOLS=1", "CLAUDE_CODE_ENABLE_TASKS=0")
	// A command still running after the user's time (2 minutes unless
	// changed) becomes a background task instead of holding the turn
	// (owner, 2026-10-21: "if a command has been running for 2 minutes or
	// more it is forced to background").
	env = append(env, claudeAutoBackground(key.background)...)
	if ms := claudeStallMillis(key.stall); ms > 0 {
		// Claude Code's own watchdog drops a reply whose bytes stopped
		// arriving and asks again on a fresh connection. Its default waits 3
		// minutes; the stream's keep-alive pings keep a slow reply alive.
		env = append(env, "CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS="+strconv.FormatInt(ms, 10))
	}
	p, err := m.startTurnProc(t.NoTools, env, "claude", args...)
	if err != nil {
		return nil, err
	}
	// A CLI that dies right away fails this write; the read loop then
	// reports why.
	_ = p.send(map[string]any{"type": "control_request", "request_id": "crush-init", "request": map[string]any{"subtype": "initialize"}})
	return &claudeLive{liveProc: liveProc[claudeKey]{p: p, lines: p.readLines(), key: key}}, nil
}

// claudeRun is one turn of a Claude Code process.
type claudeRun struct {
	ctx  context.Context
	m    *Model
	t    Turn
	p    *proc
	live *claudeLive
	ctl  *claudeTurn
	// finished is set once the turn ended normally, so the process may be
	// kept.
	finished bool
	// promptTaken is set once Claude took in this turn's prompt. Results
	// before it end a reply it started on its own; the prompt's own result
	// may carry a background notice's origin when one was folded into it.
	promptTaken bool
	started     bool

	// Claude takes messages written mid-turn in at its next tool result, or
	// runs them right after the turn if it was already answering.
	sent      steered
	stopSteer func()
	// steerWait is armed while waiting on steered messages after a result;
	// Claude doesn't echo every message it's given, and an unconfirmed one
	// must not hold the turn open forever. Crush runs it next instead.
	steerWait <-chan time.Time
	// interrupted counts results since the turn was interrupted.
	interrupted int

	// calls holds the Crush tool name and input per tool_use ID, for
	// results and approvals.
	calls map[string][2]string
	// Classification arrives with the completed assistant block, after its
	// thinking deltas. Hold those deltas so narration never enters reasoning.
	thinking    strings.Builder
	recordUsage func(claudeLine) error
	// lastThinkingPing keeps "still thinking" activity to one a second.
	lastThinkingPing time.Time

	lastContextRequest time.Time
	contextSupported   bool
}

func runClaude(ctx context.Context, m *Model, t Turn) error {
	key := claudeKey{dir: m.Dir, model: m.ID, effort: t.Effort, account: m.Account, fast: m.ServiceTier == "fast", ultracode: m.Ultracode, bypass: !t.NoTools && m.autoApproved(t.SessionID), noMCP: m.NoMCP, env: strings.Join(t.Env, "\x00"), hasInstructions: t.Instructions != "", stall: t.StallRetry, background: t.AutoBackground}
	// A sub-agent runs one turn, so its process isn't kept for more.
	keep := !t.NoTools && t.SessionID != "" && !m.Guarded
	var live *claudeLive
	if keep {
		key.background = keptBackground(t.SessionID, key.background)
		live = claudeSessions.take(t.SessionID, key, t.Resume)
		if live != nil {
			// This turn now holds the session's run.
			live.letGo(nil)
		}
	}
	fresh := live == nil
	if fresh && t.Continue {
		return nil // the process that replied is gone
	}
	if fresh {
		var err error
		if live, err = startClaude(m, t, key); err != nil {
			return err
		}
	}
	p := live.p
	t.Emit = p.reviewEvents(t.Emit)
	r := &claudeRun{ctx: ctx, m: m, t: t, p: p, live: live, ctl: &claudeTurn{p: p}, calls: map[string][2]string{}}
	if t.SessionID != "" && !t.NoTools {
		defer onBackground(t.SessionID, r.background)()
	}
	defer func() {
		if r.finished && keep && live.native != "" {
			keepClaude(t.SessionID, live)
		} else {
			p.finish()
		}
	}()
	stop := p.watchCancel(ctx, r.interrupt)
	defer stop()

	pending := live.pending
	live.pending = nil
	r.promptTaken = t.Continue
	if t.Continue {
		if len(pending) == 0 {
			r.finished = true
			return nil // already shown by another turn
		}
	} else {
		_ = p.send(claudePrompt(withSavedImagePaths(t.Prompt, t.Attachments), t.Attachments))
	}

	r.stopSteer = r.startSteer()
	defer func() { r.stopSteer() }()

	r.recordUsage = claudeUsageRecorder(r.t.Emit)
	if done, err := r.readLoop(pending); done {
		return err
	}
	if err := r.flushThinking(false); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if fresh && !r.started && t.Fork != nil {
		return fmt.Errorf("%w: %v", ErrNoFork, exitError("claude", p))
	}
	if fresh && !r.started && t.Resume != "" {
		return ErrResume
	}
	return exitError("claude", p)
}

// keptBackground is the background time a turn's key takes: the session's
// kept process's own while a task it started still runs, so a changed
// setting doesn't close that process and end its tasks; the new time is
// taken up by the first turn after they finish. Until then Crush's own
// watcher still moves a command at the new time when that is the shorter.
func keptBackground(sessionID string, want time.Duration) time.Duration {
	if kept, ok := claudeSessions.peek(sessionID); ok && kept.busy() {
		return kept.key.background
	}
	return want
}

// background handles Ctrl+B by asking Claude Code to move its running
// tasks to the background.
func (r *claudeRun) background() bool {
	r.ctl.ctrlB.Store(true)
	return r.p.send(map[string]any{"type": "control_request", "request_id": "crush-ctrl-b", "request": map[string]any{"subtype": "background_tasks"}}) == nil
}

// readLoop handles lines left over from an earlier turn, then the process's
// output, until the turn ends. done reports that runClaude should return
// err; otherwise the process's output ended.
func (r *claudeRun) readLoop(pending [][]byte) (done bool, err error) {
	for {
		var raw []byte
		if len(pending) > 0 {
			raw, pending = pending[0], pending[1:]
		} else {
			select {
			case line, ok := <-r.live.lines:
				if !ok {
					return false, nil
				}
				raw = line
			case <-r.steerWait:
				// Claude has the messages and may still run them; queueing
				// them again would get them answered twice. They count as
				// taken, and a late reply comes as an unprompted one.
				r.stopSteer()
				if err := r.ctx.Err(); err != nil {
					r.finished = true
					return true, err
				}
				for _, text := range r.sent.takeAll() {
					if err := r.t.Emit(Event{Type: EventUserMessage, Text: text}); err != nil {
						return true, err
					}
				}
				r.finished = true
				return true, nil
			}
		}
		var line claudeLine
		if json.Unmarshal(raw, &line) != nil {
			continue
		}
		r.live.track(line)
		if line.ParentToolUseID != "" {
			continue // a sub-agent's own steps; its result comes as a tool result
		}
		var done bool
		var err error
		if r.ctx.Err() != nil {
			done, err = r.handleInterrupted(line)
		} else {
			done, err = r.handleLine(line, raw)
		}
		if done || err != nil {
			return true, err
		}
	}
}

// claudeStallMillis is the CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS for a stall
// limit, or 0 to leave Claude Code's own. Claude takes nothing under 10 s.
func claudeStallMillis(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return max(d.Milliseconds(), 10_000)
}

// claudeBashTimeout is Claude Code's own time limit for a foreground Bash
// command that names none (BASH_DEFAULT_TIMEOUT_MS).
const claudeBashTimeout = 2 * time.Minute

// claudeAutoBackground caps Claude Code's foreground Bash wait (its own
// setting): past it the command moves to the background. Claude Code moves
// a command at its time limit too, so a cap longer than that limit raises
// the limit with it, unless the user's own environment already sets a limit
// at least that long. Claude Code's own helpers never move a command to the
// background, so for them the raised limit is how long a command may run
// before it is stopped: the user's time instead of 2 minutes.
func claudeAutoBackground(after time.Duration) []string {
	if after <= 0 {
		after = autoBackgroundAfter
	}
	ms := strconv.FormatInt(after.Milliseconds(), 10)
	env := []string{"CLAUDE_CODE_AUTO_BACKGROUND_TIMEOUT_MS=" + ms}
	own, _ := strconv.ParseInt(os.Getenv("BASH_DEFAULT_TIMEOUT_MS"), 10, 64)
	if after > claudeBashTimeout && own < after.Milliseconds() {
		env = append(env, "BASH_DEFAULT_TIMEOUT_MS="+ms)
	}
	return env
}
