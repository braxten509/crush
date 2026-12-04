// AGY's own helpers (cliagent/agy_helpers.go), kept with each chat's hub so
// the chat's helper list shows them beside its crush spawn helpers. They
// have no Crush chat, and Crush can't stop one: they stop with AGY's turn.
package agent

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/agent/cliagent"
)

// agyHelperPrefix starts the ID of an AGY helper in a chat's helper list.
const agyHelperPrefix = "agy:"

// maxEndedAGYHelpers is how many of a chat's ended AGY helpers are kept.
const maxEndedAGYHelpers = 20

// ErrBuiltinHelper refuses to stop one of AGY's own helpers on its own.
var ErrBuiltinHelper = errors.New("AGY's own helpers stop with AGY; stop the chat to stop them")

// agyHelperList holds AGY's own helpers by chat, oldest first.
type agyHelperList map[string][]cliagent.AGYHelper

// noteAGYHelper keeps a helper that started or ended and tells the apps.
func (h *taskHub) noteAGYHelper(sessionID string, helper cliagent.AGYHelper) {
	h.mu.Lock()
	if h.agyHelpers == nil {
		h.agyHelpers = agyHelperList{}
	}
	list := h.agyHelpers[sessionID]
	if i := slices.IndexFunc(list, func(x cliagent.AGYHelper) bool { return x.ID == helper.ID }); i >= 0 {
		list[i] = helper
	} else {
		list = append(list, helper)
	}
	h.agyHelpers[sessionID] = trimEndedAGYHelpers(list)
	h.mu.Unlock()
	h.publish(agyHelperTask(sessionID, helper))
}

// endAGYHelpers ends the chat's AGY helpers still working once its AGY turn
// is over: AGY keeps a turn open while its helpers work and stops them when
// the turn is stopped.
func (h *taskHub) endAGYHelpers(sessionID string, now time.Time) {
	h.mu.Lock()
	list := h.agyHelpers[sessionID]
	var ended []cliagent.AGYHelper
	for i := range list {
		if list[i].Ended.IsZero() {
			list[i].Ended = now
			ended = append(ended, list[i])
		}
	}
	h.mu.Unlock()
	for _, helper := range ended {
		h.publish(agyHelperTask(sessionID, helper))
	}
}

// chatAGYHelpers lists the chat's AGY helpers as the chat's helpers.
func (h *taskHub) chatAGYHelpers(sessionID string) []Task {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Task, 0, len(h.agyHelpers[sessionID]))
	for _, helper := range h.agyHelpers[sessionID] {
		out = append(out, agyHelperTask(sessionID, helper))
	}
	return out
}

// trimEndedAGYHelpers keeps every helper still working and the newest
// [maxEndedAGYHelpers] ended ones.
func trimEndedAGYHelpers(list []cliagent.AGYHelper) []cliagent.AGYHelper {
	ended := 0
	for _, helper := range list {
		if !helper.Ended.IsZero() {
			ended++
		}
	}
	for i := 0; ended > maxEndedAGYHelpers && i < len(list); {
		if list[i].Ended.IsZero() {
			i++
			continue
		}
		list = slices.Delete(list, i, i+1)
		ended--
	}
	return list
}

// agyHelperTask is an AGY helper as one of the chat's helpers.
func agyHelperTask(sessionID string, helper cliagent.AGYHelper) Task {
	t := Task{
		ID:        agyHelperPrefix + helper.ID,
		SessionID: sessionID,
		Name:      helper.Name,
		CLI:       "agy",
		Status:    TaskRunning,
		Started:   helper.Started,
		Ended:     helper.Ended,
		Builtin:   true,
	}
	if !helper.Ended.IsZero() {
		t.Status, t.Delivered = TaskDone, true
	}
	return t
}

// isAGYHelper reports whether a helper ID names one of AGY's own helpers.
func isAGYHelper(id string) bool { return strings.HasPrefix(id, agyHelperPrefix) }

// ChatAGYHelpers lists AGY's own helpers of a chat, from every hub.
func ChatAGYHelpers(sessionID string) []Task {
	hubsMu.Lock()
	list := slices.Clone(hubs)
	hubsMu.Unlock()
	var out []Task
	for _, h := range list {
		out = append(out, h.chatAGYHelpers(sessionID)...)
	}
	return out
}
