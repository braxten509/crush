package cliagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/secretguard"
	"github.com/charmbracelet/crush/internal/version"
)

// Codex is driven through `codex app-server`, its JSON-RPC protocol for rich
// clients (the one its IDE extension uses). `codex app-server generate-ts`
// prints the schema.

type codexItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Phase            string          `json:"phase"`
	Command          string          `json:"command"`
	Cwd              string          `json:"cwd"`
	Path             string          `json:"path"`
	Status           string          `json:"status"`
	AggregatedOutput *string         `json:"aggregatedOutput"`
	ExitCode         *int            `json:"exitCode"`
	Changes          []codexChange   `json:"changes"`
	Server           string          `json:"server"`
	Tool             string          `json:"tool"`
	Arguments        json.RawMessage `json:"arguments"`
	Result           *struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Query   string `json:"query"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type codexChange struct {
	Path string `json:"path"`
	Kind struct {
		Type string `json:"type"`
	} `json:"kind"`
	Diff string `json:"diff"`
}

type codexParams struct {
	ThreadID   string    `json:"threadId"`
	TurnID     string    `json:"turnId"`
	Item       codexItem `json:"item"`
	ItemID     string    `json:"itemId"`
	Delta      string    `json:"delta"`
	Command    string    `json:"command"`
	TokenUsage *struct {
		ModelContextWindow int64             `json:"modelContextWindow"`
		Last               codexTokenCounts  `json:"last"`
		Total              *codexTokenCounts `json:"total"`
	} `json:"tokenUsage"`
	Turn struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"turn"`
}

const (
	codexInitID   = "1"
	codexThreadID = "2"
	codexTurnID   = "3"
	// Listing hooks and trusting Crush's secrets guard, between
	// initializing and starting the thread.
	codexHooksID = "hooks"
	codexTrustID = "hooks-trust"
)

// codexGuardHook adds Crush's secrets guard as a PreToolUse hook through a
// session flag, which Codex reads like its config.toml.
func codexGuardHook() string {
	return fmt.Sprintf(`hooks.PreToolUse=[{matcher=".*",hooks=[{type="command",command=%s,timeout=10,statusMessage="Checking secrets"}]}]`, strconv.Quote(secretguard.HookCommand()))
}

// codexGuardTrust returns the request that trusts Crush's secrets guard, or
// nil when it is trusted already. Codex skips new hooks until they are
// trusted, and it records trust by the hook's hash, so only this exact
// command is trusted.
func codexGuardTrust(result json.RawMessage) map[string]any {
	var res struct {
		Data []struct {
			Hooks []struct {
				Key         string `json:"key"`
				Command     string `json:"command"`
				Source      string `json:"source"`
				CurrentHash string `json:"currentHash"`
				TrustStatus string `json:"trustStatus"`
			} `json:"hooks"`
		} `json:"data"`
	}
	_ = json.Unmarshal(result, &res)
	for _, d := range res.Data {
		for _, h := range d.Hooks {
			if h.Source == "sessionFlags" && h.Command == secretguard.HookCommand() && h.TrustStatus != "trusted" && h.CurrentHash != "" {
				return map[string]any{"id": codexTrustID, "method": "config/value/write", "params": map[string]any{
					"keyPath":       fmt.Sprintf("hooks.state.%s.trusted_hash", strconv.Quote(h.Key)),
					"value":         h.CurrentHash,
					"mergeStrategy": "replace",
				}}
			}
		}
	}
	return nil
}

// codexKey is what a live Codex process's thread was started with; a turn
// that needs anything else starts a new one.
type codexKey struct {
	dir, model, tier, approval, sandbox, account string
	noMCP                                        bool
	// env is the extra process environment ([Turn.Env]); a kept process
	// started without a chat's tracking variables must not be reused.
	env string
}

// codexLive is a Codex process kept open between the turns of one Crush
// session, so commands it moved to the background keep running and the
// model can check on them, and follow-ups skip its startup.
type codexLive struct {
	liveProc[codexKey]
	terminals   *codexTerminals
	thread      string
	creditModel string
	creditTier  string
}

func (l *codexLive) resumeID() string { return l.thread }

// codexSessions holds the live processes, one per Crush session.
// ponytail: a turn with other settings closes one, stopping any commands it
// moved to the background; so does [claudeIdle] without a turn.
var codexSessions = newLivePool[codexKey, *codexLive]()

// codexCtrlB is what Codex is told after Ctrl+B interrupted its turn; the
// interrupt kept it from learning the commands' terminal sessions.
func codexCtrlB(sessions []string) string {
	if len(sessions) == 0 {
		return "Crush requested that the command move to the background, but Codex did not confirm a running terminal. It may have finished or stopped. Check its result and any files it changed before deciding whether to retry it, then continue the original task."
	}
	return "Crush moved the command you were waiting on to the background. It is still running in terminal session " + strings.Join(sessions, ", ") + " (poll it with write_stdin and empty input), so don't start it again and don't wait for it now: carry on with anything else, or say in a sentence that it's running in the background and end your turn."
}

// codexRun is one turn of a Codex app-server process: what it was started
// with, the thread and turn it drives, and what it has reported so far.
type codexRun struct {
	ctx     context.Context
	m       *Model
	t       Turn
	p       *proc
	credits codexTurnCredits

	approval, sandbox string
	threadID          string
	// active holds the thread and turn IDs, read by the cancel watcher.
	active atomic.Pointer[[2]string]
	// finished is set once the turn completed, so the process may be kept.
	finished bool

	// Messages queued mid-turn go in through turn/steer; Codex reports each
	// as a userMessage item when the model takes it in.
	sent      steered
	steers    int
	stopSteer func()

	contextSettings                               codexContextSettings
	catalogWindow, catalogLimit, effectivePercent int64
	reportedWindow                                int64
	contextRequested                              bool
	compacting                                    bool
	lastActivity                                  time.Time
	// cue says what the model is likely doing once Codex goes quiet.
	// Codex reports a tool call only once the model has written all of
	// it, which can take a minute for a long patch.
	cue writingCue
	// writing stays true while Codex prepares tool input without streaming
	// it. Silence here is expected, just as it is for an open tool call.
	writing         bool
	writingDeferred bool // the quiet-writing grace has already been granted

	// stallRetries counts the turns interrupted because the model's reply
	// stopped arriving; retrying is set while such a turn winds down.
	stallRetries   int
	retrying       bool
	sawModelOutput bool
	stall          *time.Timer
	retryErrs      chan string
	// openItems holds the items Codex started and has not completed, such
	// as a running tool call, by type; while any is open, silence is expected.
	openItems map[string]string
	// approvals counts requests waiting on the user.
	approvals atomic.Int32

	// Ctrl+B interrupts the turn: Codex keeps its commands running in
	// their terminal sessions, and a new turn tells the model so.
	running          atomic.Int32 // commands in progress
	ctrlB, movedToBg atomic.Bool
	openCmds         map[string]time.Time
	terminals        *codexTerminals
	backgrounded     map[string]bool // their results are already shown

	// Crush tool name and input per item (file changes expand to one call
	// per file), and command output streamed so far.
	calls    map[string][2]string
	changes  map[string][]codexChange
	output   map[string]*strings.Builder
	textOpen bool
	reasoned bool // thinking was shown, so a new part starts on its own line
}

func runCodex(ctx context.Context, m *Model, t Turn) error {
	r := newCodexRun(ctx, m, t)
	key := codexKey{dir: m.Dir, model: m.ID, tier: m.ServiceTier, approval: r.approval, sandbox: r.sandbox, account: m.Account, noMCP: m.NoMCP, env: strings.Join(t.Env, "\x00")}
	// A sub-agent runs one turn, so its process isn't kept for more.
	keep := !t.NoTools && t.SessionID != "" && !m.Guarded
	live, lines, err := r.open(keep, key)
	if err != nil {
		return err
	}
	p := r.p
	r.t.Emit = p.reviewEvents(r.t.Emit)
	r.catalogWindow, r.catalogLimit, r.effectivePercent = codexCatalogContext(m.ID)
	defer func() {
		if r.finished && keep && r.threadID != "" {
			parked := &codexLive{
				liveProc:    liveProc[codexKey]{p: p, lines: lines, key: key, onEnd: r.terminals.end},
				thread:      r.threadID,
				terminals:   r.terminals,
				creditModel: r.credits.selectedModel, creditTier: r.credits.tier,
			}
			codexSessions.keep(t.SessionID, parked, parked.readTerminal, r.terminals.busy, nil)
		} else {
			r.terminals.end()
			p.finish()
		}
	}()

	stop := p.watchCancel(ctx, r.cancel)
	defer stop()

	r.stopSteer = pollSteerInputRetry(r.t, func() bool { return r.active.Load() != nil }, r.steer)
	defer r.stopSteer()

	if p.stderr != nil {
		p.stderr.setOnLine(r.onStderrLine)
		defer p.stderr.setOnLine(nil)
	}

	if err := r.begin(live != nil); err != nil {
		return err
	}

	if t.SessionID != "" && !t.NoTools {
		defer onBackground(t.SessionID, r.background)()
	}

	done, err := r.readLoop(lines)
	if active := r.active.Load(); r.finished || (active != nil && active[1] != "") {
		RefreshLimitsDuringTurn(ctx, config.TypeCodexCLI, m.Account)
	}
	if !done && ctx.Err() != nil {
		err = ctx.Err()
	} else if !done && live != nil {
		err = errors.New("Codex: the kept process ended")
	} else if !done {
		err = exitError("codex", p)
	}
	if err != nil && t.Fork != nil && r.threadID == "" && ctx.Err() == nil {
		// The fork failed before the branch's thread existed.
		return fmt.Errorf("%w: %v", ErrNoFork, err)
	}
	return err
}

// newCodexRun prepares a Codex turn, picking the approval policy and
// sandbox from the session's permissions.
func newCodexRun(ctx context.Context, m *Model, t Turn) *codexRun {
	r := &codexRun{
		ctx: ctx, m: m, t: t,
		credits:      codexTurnCredits{selectedModel: m.ID, tier: m.ServiceTier},
		terminals:    &codexTerminals{},
		retryErrs:    make(chan string, 1),
		openCmds:     map[string]time.Time{},
		backgrounded: map[string]bool{},
		openItems:    map[string]string{},
		calls:        map[string][2]string{},
		changes:      map[string][]codexChange{},
		output:       map[string]*strings.Builder{},
	}
	// Crush's permission prompts replace Codex's own; the sandbox still
	// applies. YOLO mode lifts both, matching Crush's own tools.
	r.approval, r.sandbox = "on-request", "workspace-write"
	if t.NoTools || m.ReadOnly {
		r.approval, r.sandbox = "never", "read-only"
	} else if m.autoApproved(t.SessionID) {
		r.approval, r.sandbox = "never", "danger-full-access"
	}
	return r
}

// open resumes the session's kept Codex process when it matches, or starts
// a new app server. It returns the kept process, if any, and the lines the
// process prints.
func (r *codexRun) open(keep bool, key codexKey) (*codexLive, <-chan []byte, error) {
	var live *codexLive
	if keep {
		live = codexSessions.take(r.t.SessionID, key, r.t.Resume)
	}
	if live != nil {
		r.p, r.threadID, r.terminals = live.p, live.thread, live.terminals
		r.credits.selectedModel, r.credits.tier = live.creditModel, live.creditTier
		return live, live.lines, nil
	}
	// Crush hands every CLI the shared memory; Codex's own stays off.
	var err error
	args := []string{"app-server", "--disable", "memories", "-c", "project_doc_max_bytes=0", "-c", codexGuardHook()}
	env := withCodexRetryLog(append(slices.Clone(r.t.Env), config.AccountEnv(r.m.Kind, r.m.Account)...))
	if r.m.NoMCP {
		args = append(args, codexNoMCPArgs(r.m.Dir, env)...)
	}
	if r.p, err = startReviewProc(r.m.Dir, env, !r.t.NoTools, "codex", args...); err != nil {
		return nil, nil, err
	}
	return nil, r.p.readLines(), nil
}

// cancel interrupts the running turn, or closes the process's input when
// no turn has started yet.
func (r *codexRun) cancel() {
	if ids := r.active.Load(); ids != nil {
		_ = r.p.send(map[string]any{"id": "4", "method": "turn/interrupt", "params": map[string]any{"threadId": ids[0], "turnId": ids[1]}})
	} else {
		r.p.closeInput()
	}
}

// begin starts the turn on a kept process, or initializes a new one; the
// turn then starts once the thread is ready.
func (r *codexRun) begin(resumed bool) error {
	if resumed {
		if err := r.t.Emit(Event{Type: EventSession, Session: r.threadID}); err != nil {
			return err
		}
		r.startTurn(codexInput(withSavedImagePaths(r.t.Prompt, r.t.Attachments), r.t.Attachments))
		return nil
	}
	_ = r.p.send(map[string]any{"id": codexInitID, "method": "initialize", "params": map[string]any{
		"clientInfo": map[string]any{"name": "crush", "title": "Crush", "version": version.Version},
		// For thread/backgroundTerminals/list after Ctrl+B.
		"capabilities": map[string]any{"experimentalApi": true},
	}})
	return nil
}

// background handles Ctrl+B: it interrupts the turn while commands run so
// they carry on in the background. It reports whether a turn was running.
func (r *codexRun) background() bool {
	if r.active.Load() == nil {
		return false
	}
	r.ctrlB.Store(true)
	if r.running.Load() > 0 {
		r.interruptForBg()
	}
	return true
}

// writingCue is what an item that just ended says about the model's next
// output.
type writingCue int

const (
	cueNone writingCue = iota
	// cueNow follows a preamble ("I'll run the tests"): a tool call comes
	// next.
	cueNow
	// cueQuiet follows a chunk of thinking: the model is writing a tool
	// call unless another chunk arrives within codexWritingQuiet.
	cueQuiet
)

// codexWritingQuiet is how long Codex stays silent after a chunk of
// thinking before Crush says the model is writing. Thinking arrives in
// chunks at most about 11 seconds apart (measured on GPT-6.1 Sol).
var codexWritingQuiet = 15 * time.Second

// Codex buffers tool input until it is complete. Give that work its native
// five-minute no-data allowance once before treating silence as a stall.
const codexWritingGrace = 5 * time.Minute

// codexMaxRetryWait is the longest silent retry sleep Codex may take before
// Crush stops waiting and surfaces the error instead of hanging.
var codexMaxRetryWait = 30 * time.Second

// codexFirstStall bounds silence before the model's very first output on a
// turn, when Codex sends neither events nor retry warnings.
var codexFirstStall = 90 * time.Second

// codexMaxSilentRetries is how many times Crush retries a turn that produced
// zero model output before failing with a clear error.
const codexMaxSilentRetries = 2

// readLoop handles the process's messages until the turn ends. done reports
// that runCodex should return err; otherwise the process's output ended.
func (r *codexRun) readLoop(lines <-chan []byte) (done bool, err error) {
	quiet := time.NewTimer(codexWritingQuiet)
	quiet.Stop()
	defer quiet.Stop()
	stall := time.NewTimer(time.Hour)
	stall.Stop()
	defer stall.Stop()
	r.stall = stall
	for {
		var raw []byte
		select {
		case line, ok := <-lines:
			if !ok {
				return false, nil
			}
			raw = line
		case msg := <-r.retryErrs:
			r.cancel()
			return true, errors.New(msg)
		case <-quiet.C:
			if r.ctx.Err() == nil {
				if err := r.emitWriting(); err != nil {
					return true, err
				}
			}
			continue
		case <-stall.C:
			if err := r.retryStalled(); err != nil {
				r.cancel()
				return true, err
			}
			continue
		}
		var msg rpcMessage
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if r.terminals.consume(r.threadID, msg) {
			continue
		}
		if msg.Method != "" && !codexSideNotice[msg.Method] {
			stall.Stop() // the model moved on
		}
		id := strings.Trim(string(msg.ID), `"`)

		// Server-to-client requests: approvals. They block on the user, so
		// answer them off the read loop.
		if msg.Method != "" && id != "" {
			quiet.Stop()
			var params codexParams
			_ = json.Unmarshal(msg.Params, &params)
			r.approvals.Add(1)
			go func() {
				defer r.approvals.Add(-1)
				codexRequest(r.ctx, r.m, r.t, r.p, msg, params, r.changes[params.ItemID])
			}()
			continue
		}
		if r.ctx.Err() != nil {
			// Interrupted: once the turn winds down the process is kept, as
			// exiting would stop the commands it runs in the background.
			r.stopSteer()
			if msg.Method == "thread/tokenUsage/updated" {
				var params codexParams
				if json.Unmarshal(msg.Params, &params) == nil {
					r.recordCreditUsage(params)
				}
			}
			if msg.Method == "turn/completed" {
				r.finished = true
				return true, r.ctx.Err()
			}
			continue
		}

		var done bool
		var err error
		if msg.Method == "" {
			// Responses to our requests.
			err = r.handleResponse(id, msg)
		} else {
			done, err = r.handleNotification(msg)
		}
		if done || err != nil {
			return true, err
		}
		if strings.HasPrefix(msg.Method, "item/") {
			if err := r.followCue(quiet); err != nil {
				return true, err
			}
		}
		if (msg.Method == "item/completed" || msg.Method == "turn/plan/updated") && r.t.StallRetry > 0 && !r.itemsOpen() {
			if codexUserItem(msg) {
				stall.Reset(r.firstStallWait())
			} else {
				stall.Reset(r.stallWait())
			}
		}
	}
}

// codexUserItem reports whether msg completes the user's own message.
func codexUserItem(msg rpcMessage) bool {
	var params codexParams
	_ = json.Unmarshal(msg.Params, &params)
	return params.Item.Type == "userMessage"
}

// codexSideNotice lists notifications that say nothing about the model's
// reply, so they neither show it is still coming nor end a stall.
var codexSideNotice = map[string]bool{
	"account/rateLimits/updated":      true,
	"thread/tokenUsage/updated":       true,
	"thread/status/changed":           true,
	"remoteControl/status/changed":    true,
	"mcpServer/startupStatus/updated": true,
	"turn/moderationMetadata":         true,
	"error":                           true,
}

// codexStallNote starts the turn that replaces one whose reply stopped
// arriving. Codex keeps what the model said and did before it.
const codexStallNote = "Your last reply stopped arriving partway (the connection to the model stalled), so Crush asked again. Carry on from where you were."

// stallWait is how long Codex may stay silent after a step ends before the
// turn is asked again. Each retry in the same turn doubles it, so a long
// command the model really is still writing gets through in the end.
func (r *codexRun) stallWait() time.Duration {
	return r.t.StallRetry << min(r.stallRetries, 6)
}

// firstStallWait allows longer initial thinking on a large prompt than the
// between-step stall retry while still bounding a silent hang.
func (r *codexRun) firstStallWait() time.Duration {
	return max(codexFirstStall, r.stallWait())
}

// itemsOpen reports whether a started item, other than a command running
// on in the background, has not completed yet.
func (r *codexRun) itemsOpen() bool {
	for id := range r.openItems {
		if !r.backgrounded[id] {
			return true
		}
	}
	return false
}

// retryStalled interrupts a turn that went silent right after a step: the
// model's next output stopped arriving (seen with a tool call stuck for
// minutes, 2026-11-02). Asking again on a new turn works at once, as the
// user's own cancel and resend did. A command running or a question to the
// user is a reason for silence, so neither is touched. If repeated retries
// still get zero model output, it returns an error instead of waiting forever.
func (r *codexRun) retryStalled() error {
	if r.ctx.Err() != nil || r.retrying || r.itemsOpen() || r.running.Load() > 0 || r.approvals.Load() > 0 || r.ctrlB.Load() || r.movedToBg.Load() {
		return nil
	}
	if r.writing && !r.writingDeferred {
		r.writingDeferred = true
		if r.stall != nil {
			r.stall.Reset(max(codexWritingGrace, r.stallWait()))
		}
		return nil
	}
	ids := r.active.Load()
	if ids == nil {
		return nil
	}
	if !r.sawModelOutput && r.stallRetries >= codexMaxSilentRetries {
		return errors.New("Codex: no response from the model (connection stalled)")
	}
	slog.Info("Codex reply stalled; asking again", "thread", ids[0], "turn", ids[1], "after", r.stallWait())
	r.retrying = true
	_ = r.p.send(map[string]any{"id": "stall", "method": "turn/interrupt", "params": map[string]any{"threadId": ids[0], "turnId": ids[1]}})
	return nil
}

var (
	ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	codexRetryInRe    = regexp.MustCompile(`retrying sampling request \([^)]*\bin\s+([0-9]+(?:\.[0-9]+)?)s\)`)
	codexRetryTurnRe  = regexp.MustCompile(`\bturn_id=([^\s]+)`)
)

// withCodexRetryLog enables Codex's retry-warning logger on stderr when the
// environment does not already configure RUST_LOG, so Crush spots long
// capacity or 429 retry sleeps right away instead of sitting silent.
func withCodexRetryLog(env []string) []string {
	for _, kv := range env {
		if strings.HasPrefix(kv, "RUST_LOG=") {
			return env
		}
	}
	if _, ok := os.LookupEnv("RUST_LOG"); ok {
		return env
	}
	return append(env, "RUST_LOG=codex_core::responses_retry=warn")
}

// codexRetryWarning parses a Codex responses_retry warning line from stderr.
func codexRetryWarning(line string) (turnID, detail string, wait time.Duration, ok bool) {
	clean := ansiEscapePattern.ReplaceAllString(line, "")
	if !strings.Contains(clean, "retrying sampling request") {
		return "", "", 0, false
	}
	if m := codexRetryInRe.FindStringSubmatch(clean); len(m) == 2 {
		if secs, err := strconv.ParseFloat(m[1], 64); err == nil && secs > 0 {
			wait = time.Duration(secs * float64(time.Second))
		}
	}
	if m := codexRetryTurnRe.FindStringSubmatch(clean); len(m) == 2 {
		turnID = m[1]
	}
	if _, after, found := strings.Cut(clean, "sampling_error="); found {
		detail = strings.TrimSpace(after)
	}
	return turnID, detail, wait, true
}

func (r *codexRun) onStderrLine(line string) {
	turnID, detail, wait, ok := codexRetryWarning(line)
	if !ok {
		return
	}
	if turnID != "" {
		if active := r.active.Load(); active != nil && active[1] != "" && active[1] != turnID {
			return
		}
	}
	if !codexFailFastError(detail, "") && wait < codexMaxRetryWait {
		return
	}
	msg := ""
	if detail != "" {
		msg = "Codex: " + detail
	} else {
		msg = fmt.Sprintf("Codex: request disconnected and paused for %s before retrying", wait.Round(time.Second))
	}
	select {
	case r.retryErrs <- msg:
	default:
	}
}

// followCue acts on what the item that just ended says comes next. Any
// other item means the model is visibly doing something, so the quiet timer
// stops.
func (r *codexRun) followCue(quiet *time.Timer) error {
	cue := r.cue
	r.cue = cueNone
	quiet.Stop()
	switch cue {
	case cueNow:
		return r.emitWriting()
	case cueQuiet:
		r.writing = true
		quiet.Reset(codexWritingQuiet)
	}
	return nil
}

func (r *codexRun) emitWriting() error {
	r.writing = true
	return r.t.Emit(Event{Type: EventActivity, Activity: ActivityWriting})
}

// steer sends a message queued mid-turn to the running turn.
func (r *codexRun) steer(text string, attachments []message.Attachment) bool {
	ids := r.active.Load()
	if ids == nil {
		return false
	}
	r.steers++
	r.sent.add(text)
	err := r.p.send(map[string]any{"id": "steer-" + strconv.Itoa(r.steers), "method": "turn/steer", "params": map[string]any{
		"threadId":       ids[0],
		"expectedTurnId": ids[1],
		"input":          codexInput(withSavedImagePaths(text, attachments), attachments),
	}})
	if err != nil {
		r.sent.take(text)
	}
	return true
}

func (r *codexRun) startTurn(input []any) {
	r.writing = false
	r.writingDeferred = false
	// Since Codex 0.169 the model's thinking is sent only when a summary
	// is asked for; without it a turn stays silent until its first tool.
	params := map[string]any{"threadId": r.threadID, "input": input, "summary": "auto"}
	if r.t.Effort != "" {
		params["effort"] = r.t.Effort
	}
	if r.m.ServiceTier != "" {
		params["serviceTier"] = r.m.ServiceTier
	}
	_ = r.p.send(map[string]any{"id": codexTurnID, "method": "turn/start", "params": params})
}

func (r *codexRun) startThread() {
	params := map[string]any{"cwd": r.m.Dir, "model": r.m.ID, "approvalPolicy": r.approval, "sandbox": r.sandbox}
	if r.m.ServiceTier != "" {
		params["serviceTier"] = r.m.ServiceTier
	}
	method := "thread/start"
	if r.t.Fork != nil {
		method, params = "thread/fork", codexForkParams(*r.t.Fork, params)
	} else if r.t.Resume != "" {
		method, params["threadId"] = "thread/resume", r.t.Resume
	} else if r.t.NoTools {
		params["ephemeral"] = true
	}
	_ = r.p.send(map[string]any{"id": codexThreadID, "method": method, "params": params})
}

func (r *codexRun) interruptForBg() {
	if ids := r.active.Load(); ids != nil && r.movedToBg.CompareAndSwap(false, true) {
		r.ctrlB.Store(false)
		_ = r.p.send(map[string]any{"id": "ctrl-b", "method": "turn/interrupt", "params": map[string]any{"threadId": ids[0], "turnId": ids[1]}})
	}
}

func (r *codexRun) reportContext() error {
	if r.t.NoTools {
		return nil
	}
	event := codexContextBudget(r.contextSettings, r.catalogWindow, r.catalogLimit, r.reportedWindow, r.effectivePercent)
	if event.ContextLimit <= 0 {
		return nil
	}
	return r.t.Emit(event)
}

func (r *codexRun) emitCall(id, name, input string) error {
	r.calls[id] = [2]string{name, input}
	r.textOpen = false
	if err := r.t.Emit(Event{Type: EventToolStart, ID: id, Name: name}); err != nil {
		return err
	}
	return r.t.Emit(Event{Type: EventToolCall, ID: id, Name: name, Input: input})
}

func (r *codexRun) emitResult(id, out string, isError bool) error {
	call := r.calls[id]
	meta := ""
	if !isError {
		meta = resultMetadata(call[0], call[1], out)
		if r.backgrounded[id] {
			meta = markBackground(call[0], meta)
		}
	}
	return r.t.Emit(Event{Type: EventToolResult, ID: id, Name: call[0], Output: out, Metadata: meta, IsError: isError})
}
