package agent

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// queueHandoff owns one atomic queue snapshot until its replacement registers.
// pending is guarded by acceptedMu; aborted and reservation by dispatchMu.
// Acceptances after the snapshot remain in the later queue.
type queueHandoff struct {
	pending     int
	wake        chan struct{}
	aborted     bool
	reservation *activeCancel
}

func (h *queueHandoff) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// Publish a new slice: concurrent queue displays can still own the old one.
func appendQueuedInOrder(calls []SessionAgentCall, call SessionAgentCall) []SessionAgentCall {
	all := append(slices.Clone(calls), call)
	order := make([]int, len(all))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(first, next int) int {
		return cmp.Compare(all[first].queueOrder, all[next].queueOrder)
	})
	ordered := make([]SessionAgentCall, 0, len(all))
	at := 0
	for _, i := range order {
		if i == len(all)-1 {
			at = len(ordered)
		}
		ordered = append(ordered, all[i])
	}
	// The user's own prompts go ahead of queued subagent reports: delivered
	// together they read as one message, and a short line trailing a long
	// report gets missed.
	if call.Report == nil {
		for at > 0 && ordered[at-1].Report != nil {
			ordered[at-1], ordered[at] = ordered[at], ordered[at-1]
			at--
		}
	}
	return ordered
}

func (s *sessionScheduler) hasAcceptedFollowUpsLocked(sessionID string) bool {
	s.acceptedMu.Lock()
	defer s.acceptedMu.Unlock()
	for _, r := range s.acceptedLeases[sessionID] {
		if r.followUp && !r.done.Load() && !r.canceled.Load() && !s.canceledBySeq(sessionID, r.seq) {
			return true
		}
	}
	return false
}

// startQueueHandoffLocked requires dispatchMu. Unlike Cancel, Interrupt
// cancels only primary acceptances; accepted follow-ups retain queue ownership.
func (s *sessionScheduler) startQueueHandoffLocked(sessionID string, interrupt bool) bool {
	h := &queueHandoff{wake: make(chan struct{}, 1)}
	var steered, retained []SessionAgentCall
	if interrupt {
		if steps, _ := s.steering.Get(sessionID); steps != nil {
			var err error
			steered, retained, err = steps.takeSteeredForInterrupt()
			if err != nil {
				slog.Error("Could not save AGY results before interrupting", "session_id", sessionID, "error", err)
				return false
			}
		}
	}
	calls, _ := s.interrupting.Take(sessionID)
	calls = append(calls, steered...)
	queued, _ := s.messageQueue.Take(sessionID)
	calls = append(calls, queued...)
	if interrupt {
		calls = slices.DeleteFunc(calls, func(c SessionAgentCall) bool {
			return c.ProgressUpdateRequired
		})
	}
	s.acceptedMu.Lock()
	for _, r := range s.acceptedLeases[sessionID] {
		if r.done.Load() || r.canceled.Load() || s.canceledBySeq(sessionID, r.seq) {
			continue
		}
		if r.followUp {
			r.handoff = h
			h.pending++
		} else if interrupt {
			r.canceled.Store(true)
		}
	}
	pending := h.pending
	s.acceptedMu.Unlock()
	if interrupt {
		s.cancelActiveLocked(sessionID)
		s.publishCanceledQueueDrops(retained)
	}
	if len(calls) == 0 && pending == 0 {
		return true
	}
	s.interrupting.Set(sessionID, calls)
	s.handoffs.Set(sessionID, h)
	go s.dispatchQueueHandoff(sessionID, h)
	return true
}

func (s *sessionScheduler) cancelHandoffLeasesLocked(sessionID string, h *queueHandoff) {
	s.acceptedMu.Lock()
	defer s.acceptedMu.Unlock()
	for _, r := range s.acceptedLeases[sessionID] {
		if r.handoff == h {
			r.canceled.Store(true)
		}
	}
}

func (s *sessionScheduler) dispatchQueueHandoff(sessionID string, h *queueHandoff) {
	mu := s.sessionMu(sessionID)
	deadline := time.Now().Add(time.Minute)
	// Real Run cleanup and lease Close wake us immediately. The ticker
	// also supports cancellation entries removed by other cleanup paths.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		mu.Lock()
		current, _ := s.handoffs.Get(sessionID)
		if current != h {
			mu.Unlock()
			return
		}
		s.acceptedMu.Lock()
		pending := h.pending
		s.acceptedMu.Unlock()
		if !s.isRunning(sessionID) && (h.aborted || pending == 0) {
			break
		}
		if time.Now().After(deadline) {
			s.cancelHandoffLeasesLocked(sessionID, h)
			drops, _ := s.interrupting.Take(sessionID)
			s.handoffs.Del(sessionID)
			mu.Unlock()
			s.publishCanceledQueueDrops(drops)
			slog.Error("Queue handoff did not finish; retained prompts canceled", "session_id", sessionID)
			// If only a lease stalled, later arrivals can still run.
			s.finishDispatch(context.Background(), sessionID, nil)
			return
		}
		mu.Unlock()
		select {
		case <-h.wake:
		case <-ticker.C:
		}
	}
	calls, _ := s.interrupting.Take(sessionID)
	calls = slices.Clone(calls)
	// Accepted calls can enter Run out of order. Their acceptance sequence
	// places them among the already queued/steered originals in this snapshot.
	slices.SortStableFunc(calls, func(first, next SessionAgentCall) int {
		return cmp.Compare(first.queueOrder, next.queueOrder)
	})
	var kept, canceled []SessionAgentCall
	for _, call := range calls {
		if h.aborted || s.canceledBySeq(sessionID, call.acceptSeq) || (call.sessionRun != nil && call.sessionRun.ctx.Err() != nil) {
			canceled = append(canceled, call)
			continue
		}
		kept = append(kept, call)
	}
	if len(kept) == 0 {
		s.handoffs.Del(sessionID)
		mu.Unlock()
		s.publishCanceledQueueDrops(canceled)
		// Recall, validation failure or Close can leave an empty snapshot.
		// Dispatch later arrivals without inheriting the finished turn's owner.
		s.finishDispatch(context.Background(), sessionID, nil)
		return
	}
	count := 1
	for count < len(kept) && s.compatibleQueuedCalls(kept[0], kept[count]) {
		count++
	}
	if count < len(kept) {
		s.requeueFrontLocked(sessionID, kept[count:])
	}
	next := s.reserveBatchLocked(kept[:count])
	h.reservation = next.batchReservation
	next.handoff = h
	// Keep the handoff marker until Run atomically registers its active
	// cancellation handle. A repeat Interrupt in this window is a no-op.
	mu.Unlock()
	s.publishCanceledQueueDrops(canceled)
	if _, err := s.host.Run(context.Background(), next); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("Queued batch after handoff failed", "session_id", sessionID, "error", err)
	}
}
