package cliagent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/secretguard"
)

// Grok, OpenCode and AGY speak the Agent Client Protocol (agentclientprotocol.com):
// JSON-RPC over stdio with session/new|load, session/prompt, streamed
// session/update notifications and session/request_permission requests.
type acpUpdate struct {
	Meta struct {
		AutoCompactThreshold int64 `json:"autoCompactThreshold"`
	} `json:"_meta"`
	SessionUpdate string          `json:"sessionUpdate"`
	Entries       any             `json:"entries"` // plan: the agent's steps
	Used          int64           `json:"used"`    // usage_update: the context in use now
	Size          int64           `json:"size"`    // usage_update: the model's context window
	Content       json.RawMessage `json:"content"`
	ToolCallID    string          `json:"toolCallId"`
	Title         string          `json:"title"`
	Kind          string          `json:"kind"`
	Status        string          `json:"status"`
	RawInput      map[string]any  `json:"rawInput"`
	Locations     []struct {
		Path string `json:"path"`
	} `json:"locations"`
	// MessageID names the agent's own message a chunk belongs to. OpenCode
	// sets it on agent_message_chunk.
	MessageID string `json:"messageId"`
}

type acpContent struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Content *struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
	} `json:"content"`
	Path    string `json:"path"`
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
	// TerminalID names the terminal Crush runs a call's command in.
	TerminalID string `json:"terminalId"`
}

type acpUsage struct {
	InputTokens      int64 `json:"inputTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	CachedReadTokens int64 `json:"cachedReadTokens"`
	ReasoningTokens  int64 `json:"reasoningTokens"`
	ThoughtTokens    int64 `json:"thoughtTokens"` // AGY's name for reasoning tokens
}

// acpTool tracks one tool call while its details stream in.
type acpTool struct {
	kind, title string
	input       map[string]any
	diff        *acpContent
	// image is the picture the call returned, from whichever update
	// carried it (an update may leave content out).
	image     *acpContent
	output    strings.Builder
	announced bool
	crushName string
}

const (
	acpInitID    = "1"
	acpSessionID = "2"
	acpPromptID  = "3"
)

// acpRun is one turn of an ACP agent.
type acpRun struct {
	ctx      context.Context
	m        *Model
	t        Turn
	p        *proc
	name     string
	setModel bool

	session atomic.Pointer[string]
	calls   map[string]*acpTool
	// terms runs the commands the agent asks Crush to run; nil when
	// Crush doesn't offer it (see [offersTerminal]).
	terms *acpTerminals
	// loading is set while session/load replays history, which is skipped.
	loading bool
	// loaded is the native session session/load opened, if any.
	loaded string

	// OpenCode folds a session/prompt sent mid-turn into the running turn
	// at its next step, then answers it with the turn's own result. It
	// sends no echo, so a message counts as taken once a tool call ends
	// and the model moves on, or once its prompt is answered. Grok would
	// only queue it as a separate turn. A step accepts one only while a
	// tool runs; sent between steps it waits for the turn to end.
	steerMu     sync.Mutex
	steerIDs    map[string]string // unanswered steered prompts
	steerN      int
	sent        steered
	prompted    atomic.Bool
	toolRunning atomic.Bool
	boundary    bool   // a tool call ended since the last confirm
	final       []byte // the turn's result, held while steered prompts are open
	stopSteer   func()
	// contextUsed and contextLimit are the last usage_update; the turn's
	// result reports all its steps together, too many for the context meter.
	contextUsed  int64
	contextLimit int64
	// AGY takes a session/prompt at any time and folds it into the turn at
	// the model's next step, answering the prompt it ends with no usage at
	// once. The message is shown at the next step boundary after that, or
	// at once when AGY was only waiting (see [acpRun.agyWaiting]).
	// usage adds up the answers to AGY's prompts: each covers only its own
	// part of the turn.
	usage      fantasy.Usage
	firstDone  bool // AGY answered the current main prompt
	agyRetried bool
	// lastUpdate is when the agent last sent a session/update, under
	// handleMu.
	lastUpdate time.Time
	// warnRaw and warnMsg hold an AGY turn warning chunk until a
	// later update proves the turn kept going, or the prompt ends on it.
	warnRaw  string
	warnMsg  string
	handleMu sync.Mutex
	// quiet fires when AGY goes silent after its text or a tool mid-turn
	// (see [agyWritingQuiet]); quietGen, under handleMu, drops a stale
	// firing. quietAfterText says the silence follows text, quietUp that
	// the timer fired, and quietShown what showQuiet showed since.
	quiet            *time.Timer
	quietGen         int
	quietAfterText   bool
	quietUp          bool
	quietShown       string
	stallTimer       *time.Timer // guarded by handleMu
	stallDeadline    time.Time
	stallShown       bool
	pendingApprovals atomic.Int32

	// AGY's own helpers (agy_helpers.go): agyLogStart is the size of AGY's
	// log of the session when the turn began, agyHelpers the watch started
	// with the turn's first helper, and agyHelpersRunning, under handleMu,
	// how many of them work.
	agyLogStart       int64
	agyHelpers        *agyHelperWatch
	agyHelperStop     chan struct{}
	agyHelperDone     chan struct{}
	agyHelpersRunning int

	// steerURL and steerPassword reach OpenCode's own server. ACP refuses a
	// second session/prompt while one runs; the server's delivery:"steer"
	// folds the message in at the next step.
	steerURL      string
	steerPassword string

	// ccSteer hands Command Code queued messages through Crush's mod; nil
	// when the mod could not be set up.
	ccSteer *commandCodeSteer

	// Markers (engine-design.md 5.11). prompts counts the prompts the
	// native session holds: those session/load replays, then each
	// session/prompt sent. Grok's marker is that count at the end of a
	// prompt. lastMessage is the OpenCode message last reported.
	prompts      int
	replayedUser bool   // the replay's last update was a user chunk
	replayedID   string // its message ID, if any
	lastMessage  string
}

// runACP drives an ACP agent started with args. setModel selects m.ID with
// session/set_config_option (or legacy session/set_model) for agents that take no model flag.
func runACP(ctx context.Context, m *Model, t Turn, name string, args []string, setModel bool) error {
	return runACPWith(ctx, m, t, name, name, args, setModel)
}

// runACPWith is runACP for an agent started through another program: bin
// runs it, name says which agent it is.
func runACPWith(ctx context.Context, m *Model, t Turn, name, bin string, args []string, setModel bool) error {
	if name == "opencode" && !t.NoTools {
		if env, signal := opencodeEnv(m.KeepsWholeContext(), t.AutoBackground); signal != "" {
			t.Env = append(slices.Clone(t.Env), env...)
			defer os.Remove(signal)
			if t.SessionID != "" {
				defer onBackground(t.SessionID, func() bool { return pressCtrlB(signal) })()
			}
		}
	}
	var ccSteer *commandCodeSteer
	if name == "commandcode" && !t.NoTools && (t.Steer != nil || t.SteerInput != nil) {
		var modArgs, env []string
		if ccSteer, modArgs, env = newCommandCodeSteer(); ccSteer != nil {
			defer ccSteer.close()
			args = append(modArgs, args...)
			t.Env = append(slices.Clone(t.Env), env...)
		}
	}
	p, err := m.startTurnProc(t.NoTools, t.Env, bin, args...)
	if err != nil {
		return err
	}
	defer p.finish()
	var terms *acpTerminals
	if offersTerminal(m, t, name) {
		terms = newACPTerminals(m.Dir)
		terms.env = t.Env
		defer terms.closeAll()
		t.Emit = terms.attach(t.Emit)
	}
	t.Emit = p.reviewEvents(t.Emit)
	r := &acpRun{
		ctx: ctx, m: m, t: t, p: p, name: name, setModel: setModel,
		terms:    terms,
		calls:    map[string]*acpTool{},
		loading:  t.Resume != "",
		steerIDs: map[string]string{},
		ccSteer:  ccSteer,
	}
	if ccSteer != nil {
		ccSteer.start(func(text string) {
			if err := r.confirm(text); err != nil {
				slog.Warn("Showing a message Command Code took in", "error", err)
			}
		})
	}

	stop := p.watchCancel(ctx, func() {
		if id := r.session.Load(); id != nil {
			_ = p.send(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": *id}})
		} else {
			p.closeInput()
		}
	})
	defer stop()

	_ = p.send(map[string]any{"jsonrpc": "2.0", "id": acpInitID, "method": "initialize", "params": map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": terms != nil},
	}})

	r.stopSteer = func() {}
	if name == "opencode" || name == "agy" || ccSteer != nil {
		r.stopSteer = r.pollSteer()
	}
	// AGY restarts steering while its turn goes on; stop the last one.
	defer func() { r.stopSteer() }()
	defer func() {
		r.handleMu.Lock()
		r.stopQuiet()
		r.stopAGYStall()
		r.handleMu.Unlock()
	}()
	defer r.stopAGYHelpers()
	for p.lines.Scan() {
		var msg rpcMessage
		if json.Unmarshal(p.lines.Bytes(), &msg) != nil {
			continue
		}
		id := strings.Trim(string(msg.ID), `"`)

		if msg.Method != "" && id != "" {
			if err := r.handleRequest(msg); err != nil {
				return err
			}
			continue
		}

		r.handleMu.Lock()
		done, err, skip := r.handleLine(id, msg)
		r.handleMu.Unlock()
		if skip {
			continue
		}
		if done || err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if t.Fork != nil && r.session.Load() == nil {
		return fmt.Errorf("%w: %v", ErrNoFork, exitError(name, p))
	}
	if t.Resume != "" && r.session.Load() == nil {
		return ErrResume
	}
	return exitError(name, p)
}

func (r *acpRun) handleRequest(msg rpcMessage) error {
	if r.name != "agy" || msg.Method != "session/request_permission" {
		go acpRequest(r.ctx, r.m, r.t, r.p, msg, r.terms)
		return nil
	}
	r.pendingApprovals.Add(1)
	go func() {
		defer r.pendingApprovals.Add(-1)
		acpRequest(r.ctx, r.m, r.t, r.p, msg, r.terms)
	}()
	r.handleMu.Lock()
	defer r.handleMu.Unlock()
	return r.noteAGYProgress()
}

// handleLine handles one message from the agent other than its requests.
// done reports that the turn ended, with err.
func (r *acpRun) handleLine(id string, msg rpcMessage) (done bool, err error, skip bool) {
	if r.name == "agy" && msg.Method == "" && msg.Error != nil {
		if reason := r.agyQuotaError(id, msg); reason != "" {
			msg.Error.Message = reason
			// A refused account can also fail while opening an existing session.
			// Retrying with a new session would lose the quota error.
			if id == acpSessionID {
				return true, fmt.Errorf("agy: %s", reason), false
			}
		}
	}
	switch {
	case msg.Method == "" && strings.HasPrefix(id, "steer-"):
		done, err = r.handleSteerResponse(id, msg)
	case msg.Method == "":
		done, err = r.handleResponse(id, msg)
	case msg.Method == "session/update" && r.loading:
		r.countReplayed(msg)
		return false, nil, true
	case msg.Method != "session/update":
		return false, nil, true
	default:
		err = r.handleUpdate(msg)
	}
	return done, err, false
}

// openSession loads the native session resume, or starts a new one when
// it is empty.
func (r *acpRun) openSession(resume string) {
	params := map[string]any{"cwd": r.m.Dir, "mcpServers": []any{}}
	method := "session/new"
	if resume != "" {
		method, params["sessionId"] = "session/load", resume
		if r.name == "agy" {
			// session/resume opens it without replaying its history.
			method = "session/resume"
		}
	}
	r.loaded = resume
	_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": acpSessionID, "method": method, "params": params})
}

// steer sends a prompt queued mid-turn to the running session. OpenCode's
// own server takes it at any step; the ACP fallback waits for a tool, the
// only time its server may fold a second prompt into the turn.
func (r *acpRun) steer(text string) bool {
	if r.steerHTTP(text) {
		return true
	}
	return r.steerPrompt(text, text)
}

// pollSteer starts handing queued messages to the agent. AGY gets images
// as file paths, as with its first prompt.
func (r *acpRun) pollSteer() func() {
	if r.name == "agy" {
		return pollSteerInputRetry(r.t, r.prompted.Load, func(text string, attachments []message.Attachment) bool {
			return r.steerPrompt(text, withImagePaths(text, attachments))
		})
	}
	if r.ccSteer != nil {
		// Command Code takes it at its next tool call, or before it would
		// stop; the mod says when, and only then is it shown as sent.
		ready := func() bool { return r.prompted.Load() && r.ccSteer.ready.Load() }
		return pollSteerInputRetry(r.t, ready, func(text string, attachments []message.Attachment) bool {
			r.sent.add(text)
			if !r.ccSteer.send(text, withImagePaths(text, attachments)) {
				r.sent.take(text)
				return false
			}
			return true
		})
	}
	return pollSteerReady(r.t, r.prompted.Load, r.steer)
}

// steerPrompt sends prompt, the queued message text, as a session/prompt
// into the running turn.
func (r *acpRun) steerPrompt(text, prompt string) bool {
	if r.name != "agy" && !r.toolRunning.Load() {
		return false
	}
	if r.name == "agy" && r.t.BeginSteerDelivery != nil && !r.t.BeginSteerDelivery(text) {
		return true // The queue handoff owns it now.
	}
	r.steerMu.Lock()
	r.steerN++
	id := "steer-" + strconv.Itoa(r.steerN)
	r.steerIDs[id] = text
	r.steerMu.Unlock()
	r.sent.add(text)
	if r.sendPrompt(*r.session.Load(), id, prompt) != nil {
		r.steerMu.Lock()
		delete(r.steerIDs, id)
		r.steerMu.Unlock()
		r.sent.take(text)
		return false
	}
	r.steerMu.Lock()
	r.prompts++
	r.steerMu.Unlock()
	return true
}

func (r *acpRun) sendPrompt(sessionID, id, prompt string) error {
	return r.p.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": prompt}},
	}})
}

// steerHTTP folds a queued prompt into the running turn through OpenCode's
// own server. Its ACP endpoint refuses a second prompt while one runs, but
// the server's delivery:"steer" is what OpenCode's own client uses.
func (r *acpRun) steerHTTP(text string) bool {
	session := r.session.Load()
	if r.steerURL == "" || r.steerPassword == "" || session == nil {
		return false
	}
	body, err := json.Marshal(map[string]any{"text": text, "delivery": "steer"})
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()
	// Once the whole request is out, the server may have taken it even if
	// its reply is lost, so it is never sent again. A reply that refuses it
	// (not 200) still means not sent.
	var written atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		written.Store(info.Err == nil)
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.steerURL+"/api/session/"+url.PathEscape(*session)+"/prompt", bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("opencode:"+r.steerPassword)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if !written.Load() {
			return false
		}
		slog.Warn("OpenCode's reply to a queued message was lost; counting it as sent", "error", err)
	} else {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
	}
	r.steerMu.Lock()
	r.prompts++
	r.steerMu.Unlock()
	// The server admitted it; a failed emit only means the chat cannot show
	// it, not that the message should be sent twice.
	_ = r.t.Emit(Event{Type: EventUserMessage, Text: text})
	return true
}

// countReplayed counts the user prompts session/load replays. A run of
// user_message_chunk updates is one prompt, or several when their message
// IDs differ.
func (r *acpRun) countReplayed(msg rpcMessage) {
	var params struct {
		Update acpUpdate `json:"update"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	u := params.Update
	if u.SessionUpdate != "user_message_chunk" {
		r.replayedUser = false
		return
	}
	r.steerMu.Lock()
	if !r.replayedUser || (u.MessageID != "" && u.MessageID != r.replayedID) {
		r.prompts++
	}
	r.steerMu.Unlock()
	r.replayedUser, r.replayedID = true, u.MessageID
}

// emitContextUsed reports the last usage_update again after the turn's own
// usage: that result sums every step, so it would otherwise replace the
// current context size with the turn's total.
func (r *acpRun) emitContextUsed() error {
	if r.contextUsed <= 0 || r.contextLimit <= 0 {
		return nil
	}
	return r.t.Emit(Event{Type: EventContextBudget, ContextLimit: r.contextLimit, ContextUsed: r.contextUsed, ContextEstimated: true})
}

// emitPromptMarker reports Grok's prompt count once a prompt ended: the
// index Grok's own rewind works with.
func (r *acpRun) emitPromptMarker() error {
	id := r.session.Load()
	if r.name != "grok" || !r.t.marks() || id == nil {
		return nil
	}
	r.steerMu.Lock()
	count := r.prompts
	r.steerMu.Unlock()
	return r.t.Emit(Event{Type: EventMarker, Marker: &Marker{Native: *id, ID: strconv.Itoa(count), Kind: MarkerPromptIndex, For: MarkerForAssistant}})
}

// emitMessageMarker reports OpenCode's own ID for the message a text chunk
// belongs to, once per message.
func (r *acpRun) emitMessageMarker(u acpUpdate) error {
	id := r.session.Load()
	if r.name != "opencode" || !r.t.marks() || id == nil || u.SessionUpdate != "agent_message_chunk" ||
		u.MessageID == "" || u.MessageID == r.lastMessage || acpText(u.Content) == "" {
		return nil
	}
	r.lastMessage = u.MessageID
	return r.t.Emit(Event{Type: EventMarker, Marker: &Marker{Native: *id, ID: u.MessageID, Kind: MarkerMessage, For: MarkerForAssistant}})
}

// confirm reports the steered prompts the agent took in.
func (r *acpRun) confirm(texts ...string) error {
	for _, text := range texts {
		if r.sent.take(text) {
			if err := r.t.Emit(Event{Type: EventUserMessage, Text: text}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *acpRun) confirmAll() error {
	r.steerMu.Lock()
	var texts []string
	for _, text := range r.steerIDs {
		texts = append(texts, text)
	}
	r.steerMu.Unlock()
	return r.confirm(texts...)
}

func (r *acpRun) openSteers() int {
	r.steerMu.Lock()
	defer r.steerMu.Unlock()
	return len(r.steerIDs)
}

// handleSteerResponse handles the answer to a steered prompt. done reports
// that the turn ended, with err.
func (r *acpRun) handleSteerResponse(id string, msg rpcMessage) (done bool, err error) {
	r.steerMu.Lock()
	text := r.steerIDs[id]
	delete(r.steerIDs, id)
	r.steerMu.Unlock()
	if msg.Error != nil {
		r.sent.take(text) // not taken; Crush runs it next
	} else if err := r.confirm(text); err != nil {
		return true, err
	}
	if r.name == "agy" {
		if err := r.noteAGYProgress(); err != nil {
			return true, err
		}
		// A message AGY took in runs as the rest of the turn, so its
		// failure (out of usage, say) is the turn's.
		if msg.Error != nil {
			return true, fmt.Errorf("%s: %s", r.name, msg.Error.Message)
		}
		// The turn ends with the last prompt's answer, which has its usage;
		// an earlier one was ended by the next message AGY took in.
		r.final = msg.Result
		return r.agyPromptAnswered()
	}
	if r.final != nil && r.openSteers() == 0 {
		return true, acpFinish(r.name, r.final, r.t.Emit)
	}
	return false, nil
}

// agyPromptAnswered ends AGY's turn once no message it took in is still
// running, or keeps steering while one is.
func (r *acpRun) agyPromptAnswered() (done bool, err error) {
	if u := acpResultUsage(r.final); u != nil {
		r.usage.InputTokens += u.InputTokens
		r.usage.OutputTokens += u.OutputTokens
		r.usage.CacheReadTokens += u.CacheReadTokens
		r.usage.ReasoningTokens += u.ReasoningTokens
	}
	if !r.firstDone {
		return false, nil // the first prompt's answer is still to come
	}
	r.stopSteer()
	if r.openSteers() > 0 {
		// The prompt was ended by a message AGY took in; that message runs
		// on in the same turn. Taken in during a step or a tool, it is shown
		// at the step after that; taken in while AGY was only waiting (on
		// one of its own helpers, say), AGY's very next step answers it.
		r.boundary = r.agyWaiting()
		r.stopSteer = r.pollSteer()
		return false, nil
	}
	finishErr := acpStop(r.name, r.final)
	if finishErr == nil && r.warnMsg != "" {
		finishErr = fmt.Errorf("%s: %s", r.name, r.warnMsg)
		if agyNotFound(r.warnMsg) && !r.agyRetried && !r.t.NoTools {
			if err := r.ctx.Err(); err != nil {
				return true, err
			}
			// Keep the completed work and ask AGY to resume the same session.
			if err := r.sendPrompt(*r.session.Load(), acpPromptID, "Continue"); err == nil {
				r.agyRetried = true
				r.firstDone, r.final, r.boundary = false, nil, false
				r.warnRaw, r.warnMsg = "", ""
				r.stopSteer = r.pollSteer()
				return false, nil
			}
		}
		r.warnRaw, r.warnMsg = "", ""
	}
	RefreshLimitsDuringTurn(r.ctx, r.m.Kind, r.m.Account)
	if r.usage != (fantasy.Usage{}) {
		if err := r.t.Emit(Event{Type: EventUsage, Usage: r.usage}); err != nil {
			return true, err
		}
	}
	if err := r.emitContextUsed(); err != nil {
		return true, err
	}
	return true, finishErr
}

// handleResponse handles the agent's response to one of Crush's requests.
// done reports that the turn ended, with err.
func (r *acpRun) handleResponse(id string, msg rpcMessage) (done bool, err error) {
	if msg.Error != nil {
		if (id == acpForkID || id == acpSessionID) && r.t.Fork != nil {
			return true, fmt.Errorf("%w: %s: %s", ErrNoFork, r.name, msg.Error.Message)
		}
		if id == acpSessionID && r.t.Resume != "" {
			return true, ErrResume
		}
		if id == "set-model" && strings.Contains(msg.Error.Message, "Method not found") {
			if sid := r.session.Load(); sid != nil {
				_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": "set-model-fallback", "method": "session/set_model", "params": map[string]any{"sessionId": *sid, "modelId": r.m.ID}})
				return false, nil
			}
		}
		if id == "set-effort" && r.name == "commandcode" {
			// A level this model does not take: run on its own default.
			if sid := r.session.Load(); sid != nil {
				return r.startPrompt(*sid)
			}
		}
		return true, fmt.Errorf("%s: %s", r.name, msg.Error.Message)
	}
	switch id {
	case acpInitID:
		if r.t.Fork != nil {
			params, err := grokForkParams(*r.t.Fork, r.m.Dir)
			if err != nil {
				return true, err
			}
			_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": acpForkID, "method": grokForkMethod, "params": params})
			return false, nil
		}
		r.openSession(r.t.Resume)
	case acpForkID:
		// The branch continues the new session: load it, as a resume does.
		forked, err := grokForkSession(msg.Result)
		if err != nil {
			return true, err
		}
		r.loading = true
		r.openSession(forked)
	case acpSessionID:
		r.loading = false
		var res struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(msg.Result, &res)
		sid := cmp.Or(res.SessionID, r.loaded)
		r.session.Store(&sid)
		if r.name == "agy" {
			// The helpers this turn starts are named in its log from here.
			if info, err := os.Stat(agyLogPath(sid)); err == nil {
				r.agyLogStart = info.Size()
			}
		}
		if r.name == "opencode" {
			r.steerURL, r.steerPassword = openCodeSteerServer(r.p)
		}
		if err := r.t.Emit(Event{Type: EventSession, Session: sid}); err != nil {
			return true, err
		}
		if r.name == "commandcode" {
			// Command Code answers requests side by side and refuses a
			// setting once a prompt runs, so each waits for the last.
			if r.setModel {
				_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": "set-model", "method": "session/set_config_option", "params": map[string]any{"sessionId": sid, "configId": "model", "value": r.m.ID}})
				return false, nil
			}
			return r.commandCodeSetEffort(sid)
		}
		if r.setModel && r.name == "agy" {
			// AGY's model option names the model without its effort.
			_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": "set-model", "method": "session/set_model", "params": map[string]any{"sessionId": sid, "modelId": r.m.ID}})
		} else if r.setModel {
			_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": "set-model", "method": "session/set_config_option", "params": map[string]any{"sessionId": sid, "configId": "model", "value": r.m.ID}})
		}
		if r.name == "opencode" && r.t.Effort != "" {
			_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": "set-effort", "method": "session/set_config_option", "params": map[string]any{"sessionId": sid, "configId": "effort", "value": r.t.Effort}})
		}
		return r.startPrompt(sid)
	case "set-model":
		if r.name == "commandcode" {
			if sid := r.session.Load(); sid != nil {
				return r.commandCodeSetEffort(*sid)
			}
		}
	case "set-effort":
		if r.name == "commandcode" {
			if sid := r.session.Load(); sid != nil {
				return r.startPrompt(*sid)
			}
		}
	case acpPromptID:
		if r.name == "agy" {
			if err := r.noteAGYProgress(); err != nil {
				return true, err
			}
			if err := r.emitPromptMarker(); err != nil {
				return true, err
			}
			r.final, r.firstDone = msg.Result, true
			return r.agyPromptAnswered()
		}
		if r.name == "commandcode" {
			RefreshLimitsDuringTurn(r.ctx, r.m.Kind, r.m.Account)
		}
		r.stopSteer()
		if err := r.emitPromptMarker(); err != nil {
			return true, err
		}
		if r.openSteers() > 0 {
			// Their answers follow; one may even run as its own turn.
			r.final = msg.Result
			return false, nil
		}
		finishErr := acpFinish(r.name, msg.Result, r.t.Emit)
		if err := r.emitContextUsed(); err != nil {
			return true, err
		}
		return true, finishErr
	}
	return false, nil
}

// startPrompt sends the turn's prompt on session sid.
func (r *acpRun) startPrompt(sid string) (bool, error) {
	_ = r.sendPrompt(sid, acpPromptID, withImagePaths(r.t.Prompt, r.t.Attachments))
	r.steerMu.Lock()
	r.prompts++
	r.steerMu.Unlock()
	r.prompted.Store(true)
	if r.name == "agy" {
		return false, r.noteAGYProgress()
	}
	return false, nil
}

// commandCodeSetEffort sets the turn's effort on a Command Code session, or
// sends the prompt at once when there is none; the prompt follows the
// effort's answer.
func (r *acpRun) commandCodeSetEffort(sid string) (bool, error) {
	if r.t.Effort == "" {
		return r.startPrompt(sid)
	}
	_ = r.p.send(map[string]any{"jsonrpc": "2.0", "id": "set-effort", "method": "session/set_config_option", "params": map[string]any{"sessionId": sid, "configId": "effort", "value": r.t.Effort}})
	return false, nil
}

// flushAGYWarning emits a held AGY warning chunk as normal text once the
// turn continues past it.
func (r *acpRun) flushAGYWarning() error {
	if r.warnRaw == "" {
		return nil
	}
	raw := r.warnRaw
	r.warnRaw, r.warnMsg = "", ""
	r.noteQuiet("agent_message_chunk", "")
	return r.t.Emit(Event{Type: EventText, Text: raw})
}

// handleUpdate handles a session/update notification.
func (r *acpRun) handleUpdate(msg rpcMessage) error {
	var params struct {
		Update acpUpdate `json:"update"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	r.lastUpdate = time.Now()
	if r.name == "agy" && r.prompted.Load() {
		switch params.Update.SessionUpdate {
		case "agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_call_update", "plan", "usage_update":
			if err := r.noteAGYProgress(); err != nil {
				return err
			}
		}
	}
	if r.name == "agy" && params.Update.SessionUpdate == "agent_message_chunk" {
		if text := acpText(params.Update.Content); text != "" {
			if warning, ok := agyTurnWarning(text); ok {
				if err := r.flushAGYWarning(); err != nil {
					return err
				}
				r.stopQuiet()
				r.warnRaw, r.warnMsg = text, warning
				return nil
			}
		}
	}
	switch u := params.Update; {
	case u.SessionUpdate == "tool_call_update" && (u.Status == "completed" || u.Status == "failed"):
		r.boundary = true
	case u.SessionUpdate == "usage_update" && r.name == "agy":
		// AGY reports the context after each model step.
		r.boundary = true
	case u.SessionUpdate == "agent_message_chunk", u.SessionUpdate == "agent_thought_chunk", u.SessionUpdate == "tool_call":
		// The model's next step, which has the messages sent before it.
		// AGY ends the prompt it was on as soon as it takes one in, mid
		// step, so its message waits for the step after.
		taken := r.boundary || r.final != nil
		if r.name == "agy" {
			taken = r.boundary && r.final != nil
		}
		if taken && r.sent.pending() > 0 {
			if err := r.confirmAll(); err != nil {
				return err
			}
		}
		r.boundary = false
	}
	if params.Update.SessionUpdate == "tool_call" &&
		(r.name == "agy" || r.name == "commandcode" || r.name == "opencode" && r.m.Kind == config.TypeOpenCodeCLI) {
		RefreshLimitsDuringTurn(r.ctx, r.m.Kind, r.m.Account)
	}
	if (r.name == "opencode" || r.name == "agy") && params.Update.SessionUpdate == "usage_update" && params.Update.Size > 0 {
		// AGY does not say where below the window it compacts.
		event := Event{Type: EventContextBudget, ContextLimit: params.Update.Size, ContextEstimated: true}
		if r.name == "opencode" {
			event = openCodeContextBudget(openCodeBudgetWindow(params.Update.Size, r.m))
		}
		event.ContextUsed = params.Update.Used
		r.contextUsed, r.contextLimit = params.Update.Used, event.ContextLimit
		if err := r.t.Emit(event); err != nil {
			return err
		}
	}
	if r.terms != nil {
		var parts []acpContent
		_ = json.Unmarshal(params.Update.Content, &parts)
		for _, c := range parts {
			if c.Type == "terminal" && c.TerminalID != "" {
				r.terms.claim(c.TerminalID, params.Update.ToolCallID)
			}
		}
	}
	if r.name == "agy" {
		switch params.Update.SessionUpdate {
		case "agent_message_chunk":
			if acpText(params.Update.Content) != "" {
				if err := r.flushAGYWarning(); err != nil {
					return err
				}
			}
		case "agent_thought_chunk", "tool_call", "tool_call_update", "plan":
			if err := r.flushAGYWarning(); err != nil {
				return err
			}
		}
		r.noteAGYHelperTool(params.Update)
		r.noteQuiet(params.Update.SessionUpdate, params.Update.Status)
	}
	if err := acpHandleUpdate(params.Update, r.calls, r.t.Emit); err != nil {
		return err
	}
	r.toolRunning.Store(len(r.calls) > 0)
	return r.emitMessageMarker(params.Update)
}

// acpFinish reports a finished session/prompt's usage and stop reason.
func acpFinish(name string, result json.RawMessage, emit func(Event) error) error {
	if u := acpResultUsage(result); u != nil {
		if err := emit(Event{Type: EventUsage, Usage: *u}); err != nil {
			return err
		}
	}
	return acpStop(name, result)
}

// acpResultUsage is a session/prompt answer's usage, if it has any.
func acpResultUsage(result json.RawMessage) *fantasy.Usage {
	var res struct {
		Usage *acpUsage `json:"usage"`
		Meta  *acpUsage `json:"_meta"`
	}
	_ = json.Unmarshal(result, &res)
	return acpTurnUsage(res.Usage, res.Meta)
}

// acpStop is the error a session/prompt answer's stop reason means.
func acpStop(name string, result json.RawMessage) error {
	var res struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(result, &res)
	switch res.StopReason {
	case "cancelled":
		return context.Canceled
	case "refusal":
		return errors.New(name + " refused to continue")
	}
	return nil
}

func acpHandleUpdate(u acpUpdate, calls map[string]*acpTool, emit func(Event) error) error {
	if u.Meta.AutoCompactThreshold > 0 {
		if err := emit(Event{Type: EventContextBudget, ContextLimit: u.Meta.AutoCompactThreshold}); err != nil {
			return err
		}
	}
	switch u.SessionUpdate {
	case "plan":
		if input, ok := todoInput(u.Entries); ok {
			return emit(Event{Type: EventTodos, Input: input})
		}
	case "agent_message_chunk":
		if c := acpText(u.Content); c != "" {
			return emit(Event{Type: EventText, Text: c})
		}
	case "agent_thought_chunk":
		if c := acpText(u.Content); c != "" {
			return emit(Event{Type: EventReasoning, Text: c})
		}
	case "tool_call", "tool_call_update":
		tc := calls[u.ToolCallID]
		if tc == nil {
			tc = &acpTool{}
			calls[u.ToolCallID] = tc
		}
		tc.kind = cmp.Or(u.Kind, tc.kind)
		if tc.title == "" || u.SessionUpdate == "tool_call" {
			tc.title = cmp.Or(u.Title, tc.title)
		}
		if len(u.RawInput) > 0 {
			tc.input = u.RawInput
		}
		if tc.input == nil && len(u.Locations) > 0 {
			tc.input = map[string]any{"path": u.Locations[0].Path}
		}
		var parts []acpContent
		_ = json.Unmarshal(u.Content, &parts)
		for i, c := range parts {
			if c.Type == "diff" {
				tc.diff = &parts[i]
			}
			if c.Content != nil && c.Content.Type == "image" && c.Content.Data != "" {
				tc.image = &parts[i]
			}
		}
		done := u.Status == "completed" || u.Status == "failed"
		// Announce once the input is known; some agents only fill it in
		// when the call starts running. OpenCode sends a shell call first
		// with only its folder, so a command waits for its text.
		if !tc.announced && (tc.ready() || tc.diff != nil || done) {
			tc.announced = true
			name, input := acpTool2Crush(tc)
			tc.crushName = name
			if err := emit(Event{Type: EventToolStart, ID: u.ToolCallID, Name: name}); err != nil {
				return err
			}
			if err := emit(Event{Type: EventToolCall, ID: u.ToolCallID, Name: name, Input: input}); err != nil {
				return err
			}
		}
		if done {
			out, data, mime := "", "", ""
			for _, c := range parts {
				if c.Content != nil && c.Content.Type == "text" {
					out += c.Content.Text
				}
			}
			if tc.image != nil {
				data, mime = tc.image.Content.Data, tc.image.Content.MimeType
			}
			failed := u.Status == "failed"
			meta := ""
			if !failed {
				_, input := acpTool2Crush(tc)
				meta = resultMetadata(tc.crushName, input, out)
				if tc.crushName == tools.ViewToolName && out == "" {
					// AGY's file reads come back without the text.
					meta = diskMetadata(tc.crushName, input, out)
				}
				if strings.Contains(out, openCodeBackgroundMark) {
					meta = markBackground(tc.crushName, meta)
				}
			}
			delete(calls, u.ToolCallID)
			return emit(Event{Type: EventToolResult, ID: u.ToolCallID, Name: tc.crushName, Output: out, Metadata: meta, Data: data, MimeType: mime, IsError: failed})
		}
	}
	return nil
}

// ready reports whether the call's input says enough to announce it.
func (tc *acpTool) ready() bool {
	if len(tc.input) == 0 {
		return false
	}
	return toolKind(tc.kind, tc.title) != "execute" || inputField(tc.input, commandFields...) != ""
}

// acpTool2Crush maps an ACP tool call onto the Crush tool with the same job,
// using its kind (see [toolKind]) and the common spellings of its input
// fields.
func acpTool2Crush(tc *acpTool) (string, string) {
	in := func(keys ...string) string { return inputField(tc.input, keys...) }
	if input, ok := todoInput(tc.input["todos"]); ok {
		return tools.TodosToolName, input
	}
	path := in(pathFields...)
	switch toolKind(tc.kind, tc.title) {
	case "execute":
		if cmd := in(commandFields...); cmd != "" {
			return tools.BashToolName, marshal(map[string]string{"command": cmd, "description": in("description")})
		}
	case "read":
		if path != "" {
			return tools.ViewToolName, marshal(map[string]string{"file_path": path})
		}
	case "edit":
		if d := tc.diff; d != nil {
			if d.OldText == "" && in("old_string", "oldString") == "" {
				return tools.WriteToolName, marshal(tools.WriteParams{FilePath: cmp.Or(d.Path, path), Content: d.NewText})
			}
			return tools.EditToolName, marshal(tools.EditParams{FilePath: cmp.Or(d.Path, path), OldString: d.OldText, NewString: d.NewText})
		}
		if content := in("content"); content != "" && path != "" {
			return tools.WriteToolName, marshal(tools.WriteParams{FilePath: path, Content: content})
		}
		if path != "" {
			return tools.EditToolName, marshal(tools.EditParams{FilePath: path, OldString: in("old_string", "oldString"), NewString: in("new_string", "newString")})
		}
	case "fetch":
		if url := in("url"); url != "" {
			return tools.WebFetchToolName, marshal(map[string]string{"url": url})
		}
	}
	name := cmp.Or(tc.title, tc.kind, "tool")
	if tc.input == nil {
		return name, "{}"
	}
	return name, marshal(tc.input)
}

func acpText(raw json.RawMessage) string {
	var c acpContent
	_ = json.Unmarshal(raw, &c)
	if c.Type == "text" {
		return c.Text
	}
	return ""
}

// acpTurnUsage prefers the standard usage field (input excludes cache
// reads); Grok instead reports its last request in _meta, input included.
func acpTurnUsage(usage, meta *acpUsage) *fantasy.Usage {
	switch {
	case usage != nil && usage.InputTokens+usage.CachedReadTokens > 0:
		return &fantasy.Usage{InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, CacheReadTokens: usage.CachedReadTokens, ReasoningTokens: usage.ReasoningTokens + usage.ThoughtTokens}
	case meta != nil && meta.InputTokens > 0:
		return &fantasy.Usage{InputTokens: meta.InputTokens - meta.CachedReadTokens, OutputTokens: meta.OutputTokens, CacheReadTokens: meta.CachedReadTokens, ReasoningTokens: meta.ReasoningTokens}
	}
	return nil
}

// offersTerminal reports whether Crush runs the agent's commands itself:
// only Grok's, whose long-lived shell hides which command changed what.
// Never for a read-only turn, whose commands must stay in its sandbox, or
// a turn without tools.
func offersTerminal(m *Model, t Turn, name string) bool {
	return name == "grok" && !m.ReadOnly && !t.NoTools
}

// acpRequest answers an agent request. Permission prompts go to Crush's
// dialog, the answer picked from the options the agent offered; terminal
// requests run the agent's commands (acp_terminal.go).
func acpRequest(ctx context.Context, m *Model, t Turn, p *proc, msg rpcMessage, terms *acpTerminals) {
	if terms != nil && strings.HasPrefix(msg.Method, "terminal/") {
		result, err := terms.handle(ctx, msg.Method, msg.Params)
		if err != nil {
			_ = p.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32603, "message": err.Error()}})
			return
		}
		_ = p.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
		return
	}
	if msg.Method != "session/request_permission" {
		_ = p.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "not supported by Crush"}})
		return
	}
	var params struct {
		ToolCall acpUpdate `json:"toolCall"`
		Options  []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	tc := &acpTool{kind: params.ToolCall.Kind, title: params.ToolCall.Title, input: params.ToolCall.RawInput}
	var parts []acpContent
	_ = json.Unmarshal(params.ToolCall.Content, &parts)
	for i, c := range parts {
		if c.Type == "diff" {
			tc.diff = &parts[i]
		}
	}
	name, input := acpTool2Crush(tc)
	allowed := !t.NoTools && !acpBlocksLaws(params.ToolCall, parts, m.Dir) && m.approve(ctx, t.SessionID, params.ToolCall.ToolCallID, name, input)
	want := "reject_once"
	if allowed {
		want = "allow_once"
	}
	for _, o := range params.Options {
		if o.Kind == want {
			_ = p.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": o.OptionID}}})
			return
		}
	}
	_ = p.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}})
}

// acpBlocksLaws checks every path and raw input in an ACP permission request,
// including multi-file diffs and location lists that acpTool2Crush collapses.
func acpBlocksLaws(call acpUpdate, parts []acpContent, dir string) bool {
	for _, c := range parts {
		if c.Type == "diff" && c.Path != "" && secretguard.IsProtectedLawPathInDir(c.Path, dir) {
			slog.Info("Refused an ACP diff touching locked law files", "path", c.Path)
			return true
		}
	}
	kind := toolKind(call.Kind, call.Title)
	if kind != "read" && kind != "fetch" {
		for _, loc := range call.Locations {
			if loc.Path != "" && secretguard.IsProtectedLawPathInDir(loc.Path, dir) {
				slog.Info("Refused an ACP tool touching locked law files", "path", loc.Path)
				return true
			}
		}
	}
	if len(call.RawInput) > 0 {
		raw, err := json.Marshal(call.RawInput)
		if err == nil && secretguard.BlocksLawsInDir(cmp.Or(call.Title, call.Kind), raw, dir) {
			slog.Info("Refused an ACP tool input touching locked law files", "tool", cmp.Or(call.Title, call.Kind))
			return true
		}
	}
	return false
}

// agyWritingQuiet is how long AGY stays silent after its text, mid-turn,
// before Crush says the model is writing. AGY sends a tool call only once
// it is whole, so a long edit is silence until then. Its text comes in
// quick chunks, and the chat says "Responding" for 5 s after the last one.
var agyWritingQuiet = 5 * time.Second

// agyWaiting reports whether AGY was only waiting, not working: none of its
// tools runs and it has sent nothing for [agyWritingQuiet]. Then the model
// step a message starts is the next one Crush sees. A long edit being
// written looks the same, so its message may show one step early. Call it
// with handleMu held.
func (r *acpRun) agyWaiting() bool {
	return !r.toolRunning.Load() && !r.lastUpdate.IsZero() && time.Since(r.lastUpdate) >= agyWritingQuiet
}

// noteQuiet starts the quiet timer after AGY's text or after one of its
// tools ends (status), and stops it once the model visibly moves on. Other
// updates leave it as it is. Call it with handleMu held.
func (r *acpRun) noteQuiet(kind, status string) {
	switch {
	case kind == "agent_message_chunk":
		r.quietAfterText = true
	case kind == "tool_call_update" && (status == "completed" || status == "failed"):
		// Silence between steps says nothing, unless a helper works.
		r.quietAfterText = false
	case kind == "agent_thought_chunk", kind == "tool_call", kind == "tool_call_update":
		r.stopQuiet()
		return
	default:
		return
	}
	r.stopQuiet()
	gen := r.quietGen
	r.quiet = time.AfterFunc(agyWritingQuiet, func() {
		r.handleMu.Lock()
		defer r.handleMu.Unlock()
		if gen != r.quietGen {
			return
		}
		r.quietGen++
		r.quietUp = true
		r.showQuiet()
	})
}

// showQuiet says what AGY's silence means once the quiet timer fired:
// waiting on one of its own helpers while one works, else writing a command
// after its text. A helper found later turns writing into waiting; waiting
// stays until AGY moves on. Call it with handleMu held.
func (r *acpRun) showQuiet() {
	if !r.quietUp || r.toolRunning.Load() {
		return
	}
	activity := ""
	switch {
	case r.agyHelpersRunning > 0:
		activity = ActivityWaitingHelper
	case r.quietAfterText && r.quietShown == "":
		activity = ActivityWriting
	}
	if activity == "" || activity == r.quietShown {
		return
	}
	r.quietShown = activity
	slog.Debug("AGY quiet; showing what it does", "activity", activity)
	_ = r.t.Emit(Event{Type: EventActivity, Activity: activity})
}

// stopQuiet stops the quiet timer. Call it with handleMu held.
func (r *acpRun) stopQuiet() {
	r.quietGen++
	r.quietUp, r.quietShown = false, ""
	if r.quiet != nil {
		r.quiet.Stop()
	}
}
