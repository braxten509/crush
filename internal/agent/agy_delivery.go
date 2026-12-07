package agent

import (
	"context"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/message"
)

// beginSteerDelivery shares the queue's lock so a prompt cannot start going
// out after an interrupt has already taken ownership of it. A write started
// before the interrupt may have reached AGY even without a reply.
func (s *cliSteps) beginSteerDelivery(text string) bool {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	// The sender keeps one unsent batch at a time. A still-unanswered
	// earlier batch may have the same text.
	for i := len(s.steered) - 1; i >= 0; i-- {
		if s.steered[i].text == text && s.ctx.Err() == nil {
			s.steered[i].deliveryStarted = true
			return true
		}
	}
	return false
}

// takeSteeredForInterrupt preserves uncertain background results as a system
// notice. System notices are visible and copyable, with no model-history
// entry. If saving fails, the original turn and its queue keep ownership.
// The caller holds the session dispatch lock.
func (s *cliSteps) takeSteeredForInterrupt() (queued, retained []SessionAgentCall, err error) {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()

	var results []string
	for _, batch := range s.steered {
		for _, call := range batch.calls {
			name, _, ok := ParseTaskNotification(call.Prompt)
			if batch.deliveryStarted && ok && name == BackgroundProcessName {
				retained = append(retained, call)
				results = append(results, call.Prompt)
			} else {
				queued = append(queued, call)
			}
		}
	}
	if len(results) > 0 {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 5*time.Second)
		defer cancel()
		notice := "AGY delivery unconfirmed. Copy this notice to resend the saved results.\n\n" + strings.Join(results, "\n\n")
		if _, err := s.a.messages.Create(ctx, s.sessionID, message.CreateMessageParams{
			Role:  message.System,
			Parts: []message.ContentPart{message.TextContent{Text: notice}},
		}); err != nil {
			return nil, nil, err
		}
	}
	s.steered = nil
	return queued, retained, nil
}
