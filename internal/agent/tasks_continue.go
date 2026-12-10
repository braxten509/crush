package agent

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"

	"github.com/charmbracelet/crush/internal/config"
)

// Follow-ups to finished sub-agents. A finished task keeps its child
// session, and the agent CLI's own conversation stays linked to it, so a
// follow-up runs there and the sub-agent remembers its earlier work. Tasks
// are listed in the project's data directory, so their IDs keep working
// after Crush restarts.

const taskHistoryFile = "task-history.json"

// taskHistoryLimit bounds the list; the oldest tasks drop off first.
const taskHistoryLimit = 500

const continuePreamble = `This is a follow-up from the agent that started you. Your earlier work in this conversation is still yours: build on it instead of starting over, and check the current state of the files first. When you're done, end with a concise report, as before.

`

func (h *taskHub) historyPath() string {
	path := h.savedTasksPath()
	if path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(path), taskHistoryFile)
}

// recordHistory lists a task so it can be continued later.
func (h *taskHub) recordHistory(entry savedTask) {
	err := editTaskFile(h.historyPath(), func(saved []savedTask) []savedTask {
		saved = slices.DeleteFunc(saved, func(s savedTask) bool {
			return s.ChildID == entry.ChildID || s.SessionID == entry.SessionID && s.ID == entry.ID
		})
		saved = append(saved, entry)
		if len(saved) > taskHistoryLimit {
			saved = saved[len(saved)-taskHistoryLimit:]
		}
		return saved
	})
	if err != nil {
		slog.Warn("Failed to list a sub-agent", "task", entry.ID, "error", err)
	}
}

// history reads the listed tasks of a session.
func (h *taskHub) history(sessionID string) []savedTask {
	var out []savedTask
	_ = editTaskFile(h.historyPath(), func(saved []savedTask) []savedTask {
		for _, s := range saved {
			if s.SessionID == sessionID {
				out = append(out, s)
			}
		}
		return saved
	})
	return out
}

// skipUsedIDs moves the task counter past the IDs an earlier Crush gave
// this session's tasks, so a new task never takes an old one's ID.
func (h *taskHub) skipUsedIDs(sessionID string) {
	highest := 0
	for _, s := range h.history(sessionID) {
		if n, ok := taskNumber(s.ID); ok && n > highest {
			highest = n
		}
	}
	h.mu.Lock()
	h.seq = max(h.seq, highest)
	h.mu.Unlock()
}

// findTask looks a session's task up by ID, in this Crush or the list.
func (h *taskHub) findTask(sessionID, id string) (Task, bool) {
	h.mu.Lock()
	t, ok := h.tasks[id]
	if ok && t.SessionID == sessionID {
		found := *t
		h.mu.Unlock()
		return found, true
	}
	h.mu.Unlock()
	for _, s := range slices.Backward(h.history(sessionID)) {
		if s.ID == id {
			return s.Task, true
		}
	}
	return Task{}, false
}

const runningMessagePreamble = `This is a message from the agent that started you, sent while you work. Take it into account and carry on; your final report still goes back to that agent.

`

const interruptPreamble = `The agent that started you stopped your current step to send this message. Read it and carry on from there; your final report still goes back to that agent.

`

// messageRunning sends an agent's `crush spawn --continue` to a task that
// is still running, as the user's message in its chat goes (owner,
// 2026-10-25): into its work, and with Interrupt its current turn is cut
// short so the message runs at once. The task keeps its conversation and
// hands on one result, after the message's turn. sent is false when the
// task is not running, so the caller follows up as usual.
func (h *taskHub) messageRunning(req TaskRequest) (reply string, sent bool, err error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return "", false, errors.New("the follow-up prompt is empty")
	}
	t, ok := h.findTask(req.Session, req.Continue)
	if !ok || !h.childRunning(t.ChildID) {
		return "", false, nil
	}
	if req.CLI != "" || req.Model != "" {
		return "", false, fmt.Errorf("task %s is still running, so it can't switch models: stop it first (crush spawn --stop %s), then continue it with --cli/--model", t.ID, t.ID)
	}
	if req.MCP && !t.MCP {
		return "", false, fmt.Errorf("task %s is still running without MCP add-ons and can't get them now: stop it first (crush spawn --stop %s), then continue it with --mcp", t.ID, t.ID)
	}
	current, box, running := h.joinRun(t.ID)
	if !running {
		// It is ending: wait out its last moments, then follow up.
		for end := time.Now().Add(5 * time.Second); h.childRunning(t.ChildID) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		return "", false, nil
	}
	preamble := runningMessagePreamble
	if req.Interrupt {
		preamble = interruptPreamble
	}
	go func() {
		result, err := current.message(box, SessionAgentCall{SessionID: t.ChildID, Prompt: preamble + prompt})
		// Waiting behind the current turn: cut it short, so the message's
		// turn comes next. A turn that ran here needs no cut.
		if req.Interrupt && result == nil && err == nil {
			current.sub.Interrupt(t.ChildID)
		}
	}()
	if req.Interrupt {
		return fmt.Sprintf("Interrupted task %s (%s): it stops its current step and reads your message now. It keeps its conversation, and its one result will still arrive as a <%s> message. Don't wait for it.", t.ID, t.Name, TaskNotificationTag), true, nil
	}
	return fmt.Sprintf("Sent to task %s (%s), which is still working: it reads your message during its current work if its tool allows, otherwise right after. It keeps its conversation, and its one result will still arrive as a <%s> message. Don't wait for it.", t.ID, t.Name, TaskNotificationTag), true, nil
}

// continueTask runs a follow-up on a finished task's child session.
func (h *taskHub) continueTask(req TaskRequest) (*Task, error) {
	ctx, release := h.reserveFollowUp(req.Session)
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil, errors.New("the follow-up prompt is empty")
	}
	prev, ok := h.findTask(req.Session, req.Continue)
	if !ok {
		return nil, fmt.Errorf("no task %q in this session", req.Continue)
	}
	if h.childRunning(prev.ChildID) {
		return nil, fmt.Errorf("task %s is still running; its result will arrive as a <%s> message, so continue it after that", prev.ID, TaskNotificationTag)
	}
	if _, err := h.c.sessions.Get(ctx, prev.ChildID); err != nil {
		return nil, fmt.Errorf("task %s's conversation is gone, so start a new task instead", prev.ID)
	}
	provider, model, err := h.continueTarget(prev, req)
	if err != nil {
		return nil, err
	}
	sameCLI := strings.EqualFold(taskProviderName(provider), prev.CLI)
	switched := !sameCLI || model.ID != prev.Model
	// A new model takes only the tuning asked for now: the old effort may
	// not be one of its levels.
	tuning := TaskRequest{Effort: req.Effort, Fast: req.Fast}
	if !switched {
		tuning = TaskRequest{Effort: cmp.Or(req.Effort, prev.Effort), Fast: req.Fast || prev.Fast}
	}
	selected, err := taskModel(provider, model, tuning)
	if err != nil {
		return nil, err
	}
	account := prev.Account
	if !sameCLI {
		account = ""
	}
	selected.Account = h.taskAccount(req.Session, provider, account)
	if req.Account != "" {
		if selected.Account, err = h.chosenAccount(provider, req.Account); err != nil {
			return nil, err
		}
	}
	if req.chat == nil {
		if selected.Account, err = h.c.checkSubAgentUsage(ctx, selected, req.Account != ""); err != nil {
			return nil, err
		}
	}
	readOnly := prev.ReadOnly || req.ReadOnly
	mcp := prev.MCP || req.MCP
	sub, m, err := h.subAgent(ctx, provider, model, selected, readOnly, mcp, prev.Dir)
	if err != nil {
		return nil, err
	}
	if switched || selected.Account != prev.Account {
		// Its chat shows the model and account it now runs on.
		if choice, err := json.Marshal(selected); err == nil {
			if _, err := h.c.sessions.SetModel(ctx, prev.ChildID, choice); err != nil {
				slog.Warn("Could not save the worker's new model with its chat", "session_id", prev.ChildID, "error", err)
			}
		}
	}
	if !config.IsCLIProviderType(provider.Type) {
		h.c.permissions.AutoApproveSession(prev.ChildID)
	}

	t := prev
	t.CLI, t.Model, t.Account = taskProviderName(provider), model.ID, selected.Account
	t.Status, t.Started, t.Ended, t.Delivered = TaskRunning, time.Now(), time.Time{}, false
	t.Effort, t.Fast, t.ReadOnly, t.MCP = selected.ReasoningEffort, tuning.Fast, readOnly, mcp
	h.mu.Lock()
	if other, taken := h.tasks[t.ID]; taken && other.ChildID != t.ChildID {
		t.ID = "" // a newer task has its ID; give it the next one
	} else if n, ok := taskNumber(t.ID); ok && n > h.seq {
		h.seq = n
	}
	h.mu.Unlock()
	// What the user typed in its chat goes as typed.
	if req.chat != nil {
		t.chat = req.chat
	} else {
		prompt = continuePreamble + prompt
	}
	started = true
	snapshot, err := h.start(ctx, release, &t, sub, m, provider, prompt)
	if err != nil {
		return nil, err
	}
	return &snapshot, nil
}

// continueTarget picks the provider and model for a follow-up: the task's
// own, unless the request names another CLI or model. A model alone stays
// on the task's CLI; a CLI alone takes its first model.
func (h *taskHub) continueTarget(prev Task, req TaskRequest) (config.ProviderConfig, catwalk.Model, error) {
	if req.CLI == "" && req.Model == "" {
		return h.taskTarget(prev)
	}
	name := cmp.Or(req.CLI, prev.CLI)
	provider, err := h.taskProvider(name)
	if err != nil {
		return config.ProviderConfig{}, catwalk.Model{}, err
	}
	model, err := providerModel(provider, req.Model)
	return provider, model, err
}

// childRunning reports whether a task on this child session is running.
func (h *taskHub) childRunning(childID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range h.tasks {
		if t.ChildID == childID && t.Status == TaskRunning {
			return true
		}
	}
	return false
}

// taskTarget finds the provider and model a task ran on.
func (h *taskHub) taskTarget(t Task) (config.ProviderConfig, catwalk.Model, error) {
	for _, p := range h.taskProviders() {
		if !strings.EqualFold(taskProviderName(p), t.CLI) {
			continue
		}
		i := slices.IndexFunc(p.Models, func(m catwalk.Model) bool { return m.ID == t.Model })
		if i < 0 {
			return config.ProviderConfig{}, catwalk.Model{}, fmt.Errorf("model %q is no longer available on %s", t.Model, t.CLI)
		}
		return p, p.Models[i], nil
	}
	return config.ProviderConfig{}, catwalk.Model{}, fmt.Errorf("%s is no longer available", t.CLI)
}
