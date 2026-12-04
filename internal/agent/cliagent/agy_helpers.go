package cliagent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// AGY's own helpers. Its invoke_subagent tool starts a helper that works on
// its own while AGY's turn stays open. AGY tells Crush when it starts one,
// through that tool call, but not when the helper ends, so Crush reads AGY's
// own log of each conversation (transcript.jsonl, one JSON line per step):
// the turn's log names each helper it created, and a helper's log ends with
// a final answer (a model step that calls no tools) once it is done. A
// helper AGY stops with manage_subagents ends at once, and every helper ends
// with the turn: AGY keeps the turn open while one works and stops them when
// the turn is stopped. A helper whose log can't be found is listed until the
// turn ends.

// AGYHelper is one of AGY's own helpers, as Crush lists it with the chat's
// helpers.
type AGYHelper struct {
	// ID is AGY's conversation ID for the helper, or "call-…" when its log
	// is unknown.
	ID string
	// Name is the role AGY gave it, such as "Code Reviewer".
	Name    string
	Started time.Time
	Ended   time.Time // zero while it works
}

var (
	// agyHelperPoll is how often a turn reads AGY's logs once it has
	// started a helper.
	agyHelperPoll = time.Second
	// agyHelperWait is how long a helper's start waits for its entry in the
	// turn's log before the helper is listed without its log.
	agyHelperWait = 10 * time.Second
)

// agyLogPath is AGY's log of one conversation.
func agyLogPath(conversation string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "antigravity-cli", "brain", conversation, ".system_generated", "logs", "transcript.jsonl")
}

// agyStep is the part of an AGY log line Crush reads.
type agyStep struct {
	Type      string            `json:"type"`
	CreatedAt time.Time         `json:"created_at"`
	Content   string            `json:"content"`
	ToolCalls []json.RawMessage `json:"tool_calls"`
}

// final reports whether the step is a model answer that calls no tools: the
// last step of a helper that is done.
func (s agyStep) final() bool { return s.Type == "PLANNER_RESPONSE" && len(s.ToolCalls) == 0 }

// agyLog reads the lines added to an AGY log since its last read.
type agyLog struct {
	path   string
	offset int64
	// skipShrunk makes a log that got shorter go on from its new end, so a
	// turn's rewritten log doesn't list its old helpers again; a helper's
	// log is read again from the start.
	skipShrunk bool
}

// read returns the complete lines added since the last read.
func (l *agyLog) read() []agyStep {
	f, err := os.Open(l.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	if info.Size() < l.offset {
		l.offset = 0
		if l.skipShrunk {
			l.offset = info.Size()
		}
	}
	if info.Size() == l.offset {
		return nil
	}
	buf := make([]byte, info.Size()-l.offset)
	n, _ := f.ReadAt(buf, l.offset)
	buf = buf[:n]
	end := bytes.LastIndexByte(buf, '\n')
	if end < 0 {
		return nil // a line still being written
	}
	l.offset += int64(end + 1)
	var steps []agyStep
	for line := range bytes.SplitSeq(buf[:end], []byte{'\n'}) {
		var s agyStep
		if json.Unmarshal(line, &s) == nil {
			steps = append(steps, s)
		}
	}
	return steps
}

// agyNewHelper is a helper the turn's log says it created.
type agyNewHelper struct{ id, log string }

// agyCreated lists the helpers a step of the turn's log says it created:
// "Created the following subagent:" (or "subagents:") and one JSON object
// for each, with its conversation ID and log.
func agyCreated(content string) []agyNewHelper {
	_, rest, ok := strings.Cut(content, "Created the following subagent")
	if !ok {
		return nil
	}
	start := strings.IndexByte(rest, '{')
	if start < 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(rest[start:]))
	var out []agyNewHelper
	for {
		var created struct {
			ConversationID string `json:"conversationId"`
			Log            string `json:"logAbsoluteUri"`
		}
		if dec.Decode(&created) != nil || created.ConversationID == "" {
			return out
		}
		path := agyLogPath(created.ConversationID)
		if u, err := url.Parse(created.Log); err == nil && u.Scheme == "file" && u.Path != "" {
			path = u.Path
		}
		out = append(out, agyNewHelper{id: created.ConversationID, log: path})
	}
}

// agyInputText is a text field of an AGY tool input; AGY's log keeps some
// values JSON-quoted.
func agyInputText(input map[string]any, key string) string {
	s, _ := input[key].(string)
	return strings.Trim(strings.TrimSpace(s), `"`)
}

// agyHelperNames names the helpers an invoke_subagent call starts, from its
// input: the Role (else the TypeName) of the call, or of each entry of its
// Subagents list. "" is a helper with no name.
func agyHelperNames(input map[string]any) []string {
	name := func(m map[string]any) string {
		return cmp.Or(agyInputText(m, "Role"), agyInputText(m, "TypeName"))
	}
	var list []any
	switch v := input["Subagents"].(type) {
	case []any:
		list = v
	case string:
		_ = json.Unmarshal([]byte(v), &list)
	}
	if len(list) == 0 {
		return []string{name(input)}
	}
	names := make([]string, 0, len(list))
	for _, item := range list {
		m, _ := item.(map[string]any)
		names = append(names, name(m))
	}
	return names
}

// agyKilled lists the helpers a manage_subagents call stops: its
// ConversationIds when its Action is "kill".
func agyKilled(input map[string]any) []string {
	if !strings.EqualFold(agyInputText(input, "Action"), "kill") {
		return nil
	}
	var ids []string
	switch v := input["ConversationIds"].(type) {
	case []any:
		for _, id := range v {
			if s, ok := id.(string); ok && s != "" {
				ids = append(ids, s)
			}
		}
	case string:
		_ = json.Unmarshal([]byte(v), &ids)
	}
	return ids
}

// agyNote is what one of the turn's tool calls tells the helper watch.
type agyNote struct {
	call   string   // the invoke_subagent call it is about
	names  []string // the helpers the call starts, once its input is known
	ended  bool     // the call ended...
	failed bool     // ...and started nothing
	killed []string // helpers a manage_subagents call stopped
	at     time.Time
}

// agyPending is a helper a call started whose entry in the turn's log is
// still to be read.
type agyPending struct {
	name  string
	call  string
	n     int       // its place among the call's helpers
	ended time.Time // when the call ended; zero while it runs
}

// agyWatched is a helper the watch follows.
type agyWatched struct {
	AGYHelper
	log    *agyLog // nil when its log is unknown
	killed bool
}

// listed is the helper as Crush lists it: one AGY gave no name is "AGY
// helper".
func (h *agyWatched) listed() AGYHelper {
	out := h.AGYHelper
	out.Name = cmp.Or(out.Name, "AGY helper")
	return out
}

// agyHelperWatch follows the helpers one AGY turn starts.
type agyHelperWatch struct {
	mu    sync.Mutex
	inbox []agyNote

	// The rest belongs to step and finish, which run one at a time.
	parent  agyLog          // the turn's own log, read from where the turn began
	calls   map[string]bool // invoke_subagent calls already in pending
	pending []agyPending
	helpers []*agyWatched
}

func newAGYHelperWatch(parentLog string, from int64) *agyHelperWatch {
	return &agyHelperWatch{parent: agyLog{path: parentLog, offset: from, skipShrunk: true}, calls: map[string]bool{}}
}

// note keeps what a tool call said for the next step. A nil watch drops it.
func (w *agyHelperWatch) note(n agyNote) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.inbox = append(w.inbox, n)
	w.mu.Unlock()
}

// step reads the logs and returns the helpers that started or ended since
// the last step.
func (w *agyHelperWatch) step(now time.Time) []AGYHelper {
	w.mu.Lock()
	notes := w.inbox
	w.inbox = nil
	w.mu.Unlock()
	var changed []*agyWatched
	mark := func(h *agyWatched) {
		if !slices.Contains(changed, h) {
			changed = append(changed, h)
		}
	}

	var killed []string
	for _, n := range notes {
		killed = append(killed, n.killed...)
		if n.call == "" {
			continue
		}
		if !w.calls[n.call] && (len(n.names) > 0 || n.ended && !n.failed) {
			w.calls[n.call] = true
			names := n.names
			if len(names) == 0 {
				names = []string{""} // ended before its input was seen
			}
			for i, name := range names {
				w.pending = append(w.pending, agyPending{name: name, call: n.call, n: i})
			}
		}
		if n.failed {
			w.pending = slices.DeleteFunc(w.pending, func(p agyPending) bool { return p.call == n.call })
		} else if n.ended {
			for i := range w.pending {
				if w.pending[i].call == n.call {
					w.pending[i].ended = n.at
				}
			}
		}
	}

	// The helpers the turn's log names take the started calls' names, in
	// the order the calls started them.
	for _, s := range w.parent.read() {
		for _, created := range agyCreated(s.Content) {
			if w.find(created.id) != nil {
				continue
			}
			h := &agyWatched{AGYHelper: AGYHelper{ID: created.id, Started: s.CreatedAt}, log: &agyLog{path: created.log}}
			if h.Started.IsZero() {
				h.Started = now
			}
			if len(w.pending) > 0 {
				h.Name = w.pending[0].name
				w.pending = w.pending[1:]
			}
			w.helpers = append(w.helpers, h)
			mark(h)
		}
	}
	// A started helper the log doesn't name in time is listed without it.
	for len(w.pending) > 0 && !w.pending[0].ended.IsZero() && now.Sub(w.pending[0].ended) >= agyHelperWait {
		p := w.pending[0]
		w.pending = w.pending[1:]
		h := &agyWatched{AGYHelper: AGYHelper{ID: fmt.Sprintf("call-%s-%d", p.call, p.n), Name: p.name, Started: p.ended}}
		w.helpers = append(w.helpers, h)
		mark(h)
	}
	for _, id := range killed {
		if h := w.find(id); h != nil && !h.killed {
			h.killed = true
			if h.Ended.IsZero() {
				h.Ended = now
				mark(h)
			}
		}
	}
	// A helper is done once its log ends with a final answer, and works
	// again when its log goes on past one.
	for _, h := range w.helpers {
		if h.log == nil || h.killed {
			continue
		}
		steps := h.log.read()
		if len(steps) == 0 {
			continue
		}
		if done := steps[len(steps)-1].final(); done == h.Ended.IsZero() {
			h.Ended = time.Time{}
			if done {
				h.Ended = now
			}
			mark(h)
		}
	}
	out := make([]AGYHelper, 0, len(changed))
	for _, h := range changed {
		out = append(out, h.listed())
	}
	return out
}

func (w *agyHelperWatch) find(id string) *agyWatched {
	for _, h := range w.helpers {
		if h.ID == id {
			return h
		}
	}
	return nil
}

// running counts the helpers still working.
func (w *agyHelperWatch) running() int {
	n := 0
	for _, h := range w.helpers {
		if h.Ended.IsZero() {
			n++
		}
	}
	return n
}

// finish ends the helpers still working, as the turn ends, and returns them.
func (w *agyHelperWatch) finish(now time.Time) []AGYHelper {
	var out []AGYHelper
	for _, h := range w.helpers {
		if h.Ended.IsZero() {
			h.Ended = now
			out = append(out, h.listed())
		}
	}
	return out
}

// noteAGYHelperTool passes AGY's helper tools to the turn's helper watch:
// the helpers an invoke_subagent call starts, and those a manage_subagents
// call stops. Call it with handleMu held, before acpHandleUpdate forgets
// an ended call.
func (r *acpRun) noteAGYHelperTool(u acpUpdate) {
	if u.SessionUpdate != "tool_call" && u.SessionUpdate != "tool_call_update" {
		return
	}
	title, input := u.Title, u.RawInput
	if tc := r.calls[u.ToolCallID]; tc != nil {
		title = cmp.Or(title, tc.title)
		if len(input) == 0 {
			input = tc.input
		}
	}
	ended := u.Status == "completed" || u.Status == "failed"
	switch {
	case strings.Contains(title, "invoke_subagent") || agyStartsHelpers(input):
		n := agyNote{call: u.ToolCallID, ended: ended, failed: u.Status == "failed", at: time.Now()}
		if len(input) > 0 {
			n.names = agyHelperNames(input)
		}
		if len(n.names) > 0 || ended {
			r.watchAGYHelpers().note(n)
		}
	case (strings.Contains(title, "manage_subagents") || input["ConversationIds"] != nil) && u.Status == "completed":
		if ids := agyKilled(input); len(ids) > 0 {
			r.agyHelpers.note(agyNote{killed: ids, at: time.Now()})
		}
	}
}

// agyStartsHelpers reports whether a tool input is invoke_subagent's, for
// a title that doesn't say so: a Subagents list, or a Prompt with a Role
// or TypeName.
func agyStartsHelpers(input map[string]any) bool {
	return input["Subagents"] != nil || input["Prompt"] != nil && (input["Role"] != nil || input["TypeName"] != nil)
}

// watchAGYHelpers starts following the turn's helpers, at its first one,
// and returns the watch; nil while AGY's session is unknown. Call it with
// handleMu held.
func (r *acpRun) watchAGYHelpers() *agyHelperWatch {
	if r.agyHelpers != nil {
		return r.agyHelpers
	}
	sid := r.session.Load()
	if sid == nil {
		return nil
	}
	r.agyHelpers = newAGYHelperWatch(agyLogPath(*sid), r.agyLogStart)
	r.agyHelperStop, r.agyHelperDone = make(chan struct{}), make(chan struct{})
	go r.followAGYHelpers()
	return r.agyHelpers
}

// followAGYHelpers reads AGY's logs every [agyHelperPoll] until the turn
// ends, and reports the helpers that started or ended.
func (r *acpRun) followAGYHelpers() {
	defer close(r.agyHelperDone)
	tick := time.NewTicker(agyHelperPoll)
	defer tick.Stop()
	for {
		select {
		case <-r.agyHelperStop:
			return
		case <-tick.C:
		}
		changed := r.agyHelpers.step(time.Now())
		r.handleMu.Lock()
		r.reportAGYHelpers(changed)
		r.handleMu.Unlock()
	}
}

// reportAGYHelpers tells Crush about the helpers that started or ended,
// and shows AGY's silence as waiting while one works. Call it with
// handleMu held.
func (r *acpRun) reportAGYHelpers(changed []AGYHelper) {
	for i := range changed {
		_ = r.t.Emit(Event{Type: EventHelper, Helper: &changed[i]})
	}
	r.agyHelpersRunning = r.agyHelpers.running()
	r.showQuiet()
}

// stopAGYHelpers stops following the turn's helpers as the turn ends; the
// ones still working end with it.
func (r *acpRun) stopAGYHelpers() {
	r.handleMu.Lock()
	watch := r.agyHelpers
	r.handleMu.Unlock()
	if watch == nil {
		return
	}
	close(r.agyHelperStop)
	<-r.agyHelperDone
	r.handleMu.Lock()
	defer r.handleMu.Unlock()
	r.reportAGYHelpers(watch.finish(time.Now()))
}
