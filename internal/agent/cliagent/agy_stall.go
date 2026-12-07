package cliagent

import (
	"log/slog"
	"time"
)

var agyStallWarningAfter = 90 * time.Second

// noteAGYProgress starts a fresh silence window on a model event. The timer
// only reports a stall, since restarting could repeat a command or an edit.
// The caller holds handleMu.
func (r *acpRun) noteAGYProgress() error {
	if r.t.NoTools {
		return nil
	}
	r.stallDeadline = time.Now().Add(agyStallWarningAfter)
	if r.stallTimer == nil {
		r.stallTimer = time.AfterFunc(agyStallWarningAfter, r.checkAGYStall)
	}
	if r.stallShown {
		r.stallShown = false
		return r.t.Emit(Event{Type: EventActivity, Activity: ActivityThinking})
	}
	return nil
}

func (r *acpRun) checkAGYStall() {
	r.handleMu.Lock()
	defer r.handleMu.Unlock()
	if r.stallTimer == nil || r.ctx.Err() != nil {
		return
	}
	if remaining := time.Until(r.stallDeadline); remaining > 0 {
		r.stallTimer.Reset(remaining)
		return
	}
	if r.toolRunning.Load() || r.agyHelpersRunning > 0 || r.pendingApprovals.Load() > 0 ||
		(r.t.WaitingForInput != nil && r.t.WaitingForInput()) {
		r.stallTimer.Reset(time.Second)
		return
	}
	r.stallTimer = nil
	r.stallShown = true
	slog.Debug("AGY turn waiting for progress", "initial_prompt_open", !r.firstDone, "follow_ups_open", r.openSteers())
	_ = r.t.Emit(Event{Type: EventActivity, Activity: ActivityWaitingAGY})
}

// stopAGYStall is called under handleMu when the turn ends.
func (r *acpRun) stopAGYStall() {
	if r.stallTimer != nil {
		r.stallTimer.Stop()
		r.stallTimer = nil
	}
}
