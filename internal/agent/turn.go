package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/agent/tools/mcp"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/gitutil"
	"github.com/charmbracelet/crush/internal/hooks"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/google/uuid"
)

// turn is the state of one call to sessionAgent.Run: how it was
// dispatched, what the model streams into, and what is published when it
// ends. The streaming callbacks are its methods. They run one at a time,
// except the tool callbacks: fantasy runs parallel tool calls concurrently,
// so those take toolResultMu and keep their sets in concurrent maps.
type turn struct {
	a    *sessionAgent
	call SessionAgentCall
	// id names this turn on its messages and RunComplete (message.TurnID).
	id string

	// promptNote tells the model how its system prompt changed since the
	// chat's steady one was sent; promptCommit records it as told once it
	// is stored with the turn's prompt (steady_prompt.go).
	promptNote   string
	promptCommit func()

	// ctx is the caller's context carrying the session ID. genCtx is the
	// run context the model streams under, canceled by cancel; ac is the
	// active-request entry that lets Cancel reach it.
	ctx         context.Context
	genCtx      context.Context
	cancel      context.CancelFunc
	ac          *activeCancel
	stopRuleErr func() error

	// chatModel is the model snapshot the whole turn runs on.
	chatModel        Model
	cliModel         *cliagent.Model
	isCLI            bool
	workDir          string
	mainBranchBefore string
	// ownWork is the last place this turn's agent itself changed a file or
	// ran git commit (helpers' steps never reach this turn's tool calls).
	ownWork      string
	promptPrefix string
	fileReview   *turnFileReview

	// queuedAgain is set when the call went (back) into the queue, which
	// then owns its headless lifetime reservation.
	queuedAgain bool
	// skipRunComplete is set when a summarization continuation keeps the
	// terminal ownership until it finishes.
	skipRunComplete bool
	// notifyOnSuccess is set once the turn finished and may notify.
	notifyOnSuccess        bool
	userMsgCreated         bool
	shouldSummarize        bool
	toolCallLimit          int
	toolCallCount          int
	visibleAssistantText   bool
	interruptedForProgress bool

	// currentAssistant is the assistant message of the current step; the
	// final one is what the turn reports.
	currentAssistant *message.Message
	currentSession   session.Session
	// sessionLock guards currentSession's usage update and stepMessages.
	sessionLock  sync.Mutex
	stepMessages []fantasy.Message
	// consumedCalls are queued calls folded into this turn.
	consumedCalls []SessionAgentCall
	// folded are the queued prompts taken in at tool boundaries this turn.
	folded []foldedPrompt
	// sanitizedToolCalls are calls whose arguments were not valid JSON.
	// Written from OnToolCall and read from OnToolResult.
	sanitizedToolCalls *csync.Map[string, bool]
	toolCallMu         sync.Mutex
	// toolResultMu serializes the tool callbacks' writes to the file review
	// and the transcript.
	toolResultMu sync.Mutex
	// completedToolCalls are the full names of tool calls that completed
	// without error this turn. Read after Stream returns, where
	// sendChannelReply uses it to tell whether the model already replied
	// on the originating channel.
	completedToolCalls *csync.Map[string, struct{}]
	// answeredToolCalls are calls that got a reply this turn; the rest are
	// settled when it ends.
	answeredToolCalls *csync.Map[string, struct{}]
}

func (a *sessionAgent) Run(ctx context.Context, call SessionAgentCall) (result *fantasy.AgentResult, retErr error) {
	defer call.Accepted.Close()
	if call.sessionRun != nil {
		ctx = call.sessionRun.ctx
	}
	t := &turn{a: a, call: call}
	defer func() {
		if !t.queuedAgain {
			releaseQueuedCall(t.call, retErr)
			fillReports(t.call, result, retErr)
			for _, consumed := range t.consumedCalls {
				fillReports(consumed, result, retErr)
			}
		}
	}()
	if err := ValidateCall(t.call); err != nil {
		return nil, err
	}

	if t.call.Channel != "" && t.call.channelMeta == nil {
		t.call.channelMeta, _ = parseChannelMeta(t.call.Prompt)
	}

	switch t.dispatch(ctx) {
	case dispatchCanceled:
		return t.cancelOnEntry(ctx)
	case dispatchQueued:
		return nil, nil
	case dispatchIdle:
		return nil, ErrSessionIdle
	case dispatchLocked:
		return nil, session.ErrChatLocked
	}

	defer t.cancel()
	// Conditional cleanup: only remove our entry if it hasn't been replaced
	// by a newer run. Without this guard, the deferred Del fires after a
	// concurrent run registers in the completion window, silently wiping
	// the new run's cancel and breaking cancellation.
	defer a.finishDispatch(ctx, t.call.SessionID, t.ac)

	// Add the session to the context. The run context (genCtx) and its
	// cancel func were already created and registered under the dispatch
	// mutex for both the accepted and in-process paths.
	t.ctx = message.WithTurnID(context.WithValue(ctx, tools.SessionIDContextKey, t.call.SessionID), t.id)
	t.call.onQueuedInput = func(calls []SessionAgentCall) { t.consumedCalls = append(t.consumedCalls, calls...) }
	defer t.publishOutcome(&retErr)
	result, err := t.run()
	if err != nil && call.batchReservation != nil && !a.isSubAgent {
		if call.NonInteractive {
			if call.fallbackMoves < nonInteractiveFallbackMoves && ctx.Err() == nil && a.handleQueuedNonInteractiveFallback != nil {
				start := call.fallbackStartModel
				if start.Provider == "" || start.Model == "" {
					start = t.chatModel.ModelCfg
				}
				if nextSettings, ok := a.handleQueuedNonInteractiveFallback(ctx, call.SessionID, start, t.chatModel.ModelCfg, err); ok {
					t.queueFallbackContinuation(nextSettings, start)
					return nil, nil
				}
			}
		} else if a.handleQueuedAccountError != nil {
			if a.handleQueuedAccountError(ctx, call.SessionID, t.chatModel.ModelCfg, err) {
				err = recoveredAccountError{err}
			}
		}
	}
	return result, err
}

// dispatchOutcome is how dispatch settled a call.
type dispatchOutcome int

const (
	// dispatchActive: the call became the session's active run.
	dispatchActive dispatchOutcome = iota
	// dispatchQueued: the session was busy, so the call was queued.
	dispatchQueued
	// dispatchCanceled: a cancel covered the accepted call before it ran.
	dispatchCanceled
	// dispatchLocked: the chat is locked or being locked (owner,
	// 2026-11-03); nothing runs or queues in it.
	dispatchLocked
	// dispatchIdle: a QueueOnly call found the session idle, so nothing
	// was queued or run.
	dispatchIdle
)

// dispatch decides, under the session's dispatch mutex, whether the call
// is canceled on entry, queued behind a busy session, or becomes the
// active run. Cancel takes the same per-session lock, so every cancel
// observes at least one of: a cancel mark, an activeRequests entry, or a
// messageQueue entry it then clears. Holding the lock across the busy
// check and the active registration also makes them atomic, so two
// concurrent in-process callers — a burst of channel events, or a channel
// event racing a typed prompt — cannot both pass the busy check and start
// two runs on the same session.
func (t *turn) dispatch(ctx context.Context) dispatchOutcome {
	a := t.a
	sessMu := a.sessionMu(t.call.SessionID)
	sessMu.Lock()

	// Checked under the lock locking takes to mark the chat, so a prompt
	// either runs before the mark or is refused after it.
	if chatHidden(ctx, a.sessions, t.call.SessionID) {
		if t.call.Accepted != nil {
			t.call.Accepted.Close()
		}
		sessMu.Unlock()
		return dispatchLocked
	}

	if t.call.Accepted != nil && (t.call.Accepted.canceled.Load() || a.canceledBySeq(t.call.SessionID, t.call.Accepted.seq)) {
		// Cancel-on-entry: a cancel arrived while this accepted run was
		// dispatched but not yet active, and this handle's accept sequence
		// is at or below the session's cancel mark. The mark is left in
		// place so sibling handles it also covers observe the same cancel;
		// release the accept reservation and drop the lock.
		t.call.Accepted.Close()
		sessMu.Unlock()
		return dispatchCanceled
	}

	active, _ := a.activeRequests.Get(t.call.SessionID)
	ownReservation := t.call.batchReservation != nil && active == t.call.batchReservation
	if a.IsSessionBusy(t.call.SessionID) && !ownReservation {
		// Busy: an earlier prompt is active. Queue this call so it is
		// folded into (or sequenced after) the active turn, and release any
		// accept reservation. A Cancel arriving after this point sees the
		// active entry and clears the queue.
		//
		// enqueueCall strips per-turn OnComplete: the caller that supplied the hook
		// (typically coordinator.Run) has its own retry/coalesce scope that
		// ends when it returns, so by the time the queue drains nobody is
		// left to consume the buffered terminal event. The queued turn falls
		// back to the default broker publish, which is what existing
		// subscribers expect. A headless session's completion callback and
		// lifetime reservation survive until the queued turn really ends.
		if t.call.sessionRun != nil && t.call.queuedSessionRunRelease == nil && t.call.sessionRun.reserve() {
			var once sync.Once
			run := t.call.sessionRun
			t.call.queuedSessionRunRelease = func(err error) {
				once.Do(func() { run.release(err) })
			}
		}
		t.queuedAgain = true
		t.call.report.handOn()
		// Queued now; once it is taken from the queue it runs like any call.
		t.call.QueueOnly = false
		a.enqueueCall(t.call)
		if t.call.Accepted != nil {
			t.call.Accepted.Close()
		}
		sessMu.Unlock()
		return dispatchQueued
	}

	if t.call.QueueOnly {
		// Only meant for a turn in progress, and there is none: the
		// caller starts a turn of its own instead.
		if t.call.Accepted != nil {
			t.call.Accepted.Close()
		}
		sessMu.Unlock()
		return dispatchIdle
	}

	// Idle: become the active run. Register the cancel func before dropping
	// the lock so a Cancel that arrives between here and assistant creation
	// is not lost.
	runCtx := context.WithValue(ctx, tools.SessionIDContextKey, t.call.SessionID)
	if a.tasks != nil {
		env := a.tasks.env(t.call.SessionID)
		if a.isSubAgent {
			env = append([]string{TasksDirEnv + "=" + a.tasks.dir, TasksSessionEnv + "="}, a.tasks.chatFolderEnv(t.call.SessionID)...)
		}
		runCtx = context.WithValue(runCtx, tools.ShellEnvContextKey, env)
	}
	t.id = uuid.NewString()
	runCtx = message.WithTurnID(runCtx, t.id)
	t.genCtx, t.cancel = context.WithCancel(runCtx)
	t.ac = &activeCancel{cancel: t.cancel, turnID: t.id}
	a.activeRequests.Set(t.call.SessionID, t.ac)
	if h, ok := a.handoffs.Get(t.call.SessionID); ok && h == t.call.handoff {
		a.handoffs.Del(t.call.SessionID)
	}
	if t.call.Accepted != nil {
		t.call.Accepted.Close()
	}
	sessMu.Unlock()
	return dispatchActive
}

const progressUpdatePrompt = "Before making another tool call, update the user briefly with what you have completed and what remains. Then continue the original task. Do not mention this reminder."

// maxProgressStops is how many times in a row the agent is stopped for a
// progress update (owner, 2026-11-14). Fable 5.2's updates came back from
// the API empty, so every stop looked unanswered and the agent was
// stopped 131 times; after this many it carries on.
const maxProgressStops = 3

// interruptOnToolCall counts tool calls since the last visible assistant
// text, a sub-agent's too unless options.interrupt_sub_agents is off. It
// cancels the active turn at the limit and queues an invisible progress
// nudge before the task resumes.
func (t *turn) interruptOnToolCall() bool {
	if t.a == nil || (t.a.isSubAgent && (t.a.cfg == nil || !t.a.cfg.Config().Options.GetInterruptSubAgents())) {
		return false
	}
	t.toolCallMu.Lock()
	if t.interruptedForProgress {
		t.toolCallMu.Unlock()
		return true
	}
	if (t.genCtx != nil && t.genCtx.Err() != nil) || (t.stopRuleErr != nil && t.stopRuleErr() != nil) {
		t.toolCallMu.Unlock()
		return false
	}
	stops := t.call.ProgressStops
	if t.visibleAssistantText {
		stops = 0
	}
	if stops >= maxProgressStops {
		t.toolCallMu.Unlock()
		return false
	}
	interrupt := t.call.ProgressUpdateRequired && !t.visibleAssistantText
	if !interrupt {
		if t.toolCallLimit <= 0 {
			t.toolCallMu.Unlock()
			return false
		}
		t.toolCallCount++
		interrupt = t.toolCallCount >= t.toolCallLimit
	}
	if !interrupt {
		t.toolCallMu.Unlock()
		return false
	}
	t.toolCallMu.Unlock()
	// Stop cancels this turn under the session's dispatch mutex. Taking it
	// before the last checks makes "not stopped yet" and "nudge queued" one
	// step: Stop either came first (genCtx is done) or finds the nudge in
	// the queue and drops it (startQueueHandoffLocked), so no hidden turn
	// follows a Stop. Only a call that will interrupt pays for the lock.
	mu := t.a.sessionMu(t.call.SessionID)
	mu.Lock()
	defer mu.Unlock()
	t.toolCallMu.Lock()
	if t.interruptedForProgress {
		t.toolCallMu.Unlock()
		return true
	}
	if (t.genCtx != nil && t.genCtx.Err() != nil) || (t.stopRuleErr != nil && t.stopRuleErr() != nil) {
		t.toolCallMu.Unlock()
		return false
	}
	if _, transitioning := t.a.handoffs.Get(t.call.SessionID); transitioning {
		t.toolCallMu.Unlock()
		return false
	}
	t.interruptedForProgress = true
	report := t.call.report
	report.handOn()
	t.call.report = nil
	t.toolCallMu.Unlock()
	if t.cancel != nil {
		t.cancel()
	}
	t.a.requeueFrontLocked(t.call.SessionID, []SessionAgentCall{{
		SessionID:              t.call.SessionID,
		Prompt:                 progressUpdatePrompt,
		Channel:                t.call.Channel,
		NonInteractive:         t.call.NonInteractive,
		channelMeta:            t.call.channelMeta,
		HiddenUserMessage:      true,
		NotRecallable:          true,
		ProgressUpdateRequired: true,
		ProgressStops:          stops + 1,
		// The nudge continues this turn, so it keeps the turn's model and
		// request settings. Without them an API chat's next request went
		// out with no thinking settings: no effort, no output limit, and no
		// drop_block, so a changed system prompt or tool list failed with
		// "Invalid signature in thinking block".
		model:            t.call.model,
		ProviderOptions:  t.call.ProviderOptions,
		MaxOutputTokens:  t.call.MaxOutputTokens,
		Temperature:      t.call.Temperature,
		TopP:             t.call.TopP,
		TopK:             t.call.TopK,
		FrequencyPenalty: t.call.FrequencyPenalty,
		PresencePenalty:  t.call.PresencePenalty,
		OnAuthRefresh:    t.call.OnAuthRefresh,
		// A sub-agent's report comes from the turn that finally ends its
		// work, so the nudge takes the call's report over; this canceled
		// turn must not fill it. A main chat's call has none.
		report: report,
	}})
	return true
}

// noteVisibleAssistantText resets the consecutive tool-call count and
// satisfies a pending progress nudge.
func (t *turn) noteVisibleAssistantText() {
	t.toolCallMu.Lock()
	defer t.toolCallMu.Unlock()
	t.visibleAssistantText = true
	t.toolCallCount = 0
}

func (t *turn) wasInterruptedForProgress() bool {
	t.toolCallMu.Lock()
	defer t.toolCallMu.Unlock()
	return t.interruptedForProgress
}

// cancelOnEntry persists a canceled turn for a call canceled before it
// became active.
//
// This path returns before the streaming defer that publishes RunComplete
// is installed, so it emits the terminal event explicitly. Without it, a
// caller waiting on RunComplete for this RunID (e.g. `crush run`, which
// ignores message events and blocks on RunComplete) would hang on an
// immediately-canceled accepted run.
func (t *turn) cancelOnEntry(ctx context.Context) (*fantasy.AgentResult, error) {
	a := t.a
	call := t.call
	if call.batchReservation != nil {
		defer a.finishDispatch(ctx, call.SessionID, call.batchReservation)
	}
	complete := notify.RunComplete{
		SessionID: call.SessionID,
		RunID:     call.RunID,
		Cancelled: true,
	}
	if err := a.persistCanceledTurn(ctx, call, call.userMessagesCreated); err != nil {
		complete.Error = err.Error()
		a.publishRunComplete(ctx, call, complete)
		return nil, err
	}
	a.publishRunComplete(ctx, call, complete)
	return nil, nil
}

// publishOutcome drains any debounced message updates and then publishes
// the authoritative RunComplete event for the turn. message.Service
// already flushes synchronously on terminal updates, but running this at
// every Run exit (success, error, panic recovery upstream) guarantees the
// contract without callers needing to know.
//
// The flush completes — meaning all per-message Publish(UpdatedEvent)
// calls have fired and been buffered into every subscriber's channel —
// before RunComplete is published. The flush-then-publish order gives
// well-behaved clients the best chance of seeing the final message event
// before RunComplete; the embedded Text field reconciles for clients that
// observe the events out of order (the pubsub broker fan-in does not
// serialize publishes from different upstream brokers).
func (t *turn) publishOutcome(retErr *error) {
	a := t.a
	// Use a context detached from the run context: workspace
	// shutdown cancels ctx before this goroutine returns, but the
	// buffered streaming deltas must still land before the DB is
	// closed. A short timeout bounds the flush.
	flushCtx, flushCancel := context.WithTimeout(context.WithoutCancel(t.ctx), 5*time.Second)
	defer flushCancel()
	flushErr := a.messages.FlushAll(flushCtx)
	if flushErr != nil {
		slog.Error("Failed to flush pending message updates after run", "error", flushErr)
	}
	if t.skipRunComplete {
		return
	}
	complete := notify.RunComplete{SessionID: t.call.SessionID, RunID: t.call.RunID, TurnID: t.id}
	if t.currentAssistant != nil {
		complete.MessageID = t.currentAssistant.ID
		complete.Text = t.currentAssistant.Content().String()
	}
	if *retErr != nil {
		complete.Error = (*retErr).Error()
		complete.Cancelled = errors.Is(*retErr, context.Canceled)
	} else if t.genCtx.Err() != nil {
		complete.Cancelled = true
	}
	// Prefer the per-call hook when supplied so the coordinator
	// can coalesce retries (e.g. unauthorized → re-auth → retry)
	// into a single user-visible terminal event. The fallback
	// must-deliver publish applies bounded-blocking semantics to
	// the authoritative terminal event so a momentarily-full
	// subscriber channel can't silently drop it and hang
	// non-interactive clients waiting on RunComplete.
	var retryOwner *sessionRun
	if t.call.batchReservation == nil {
		retryOwner = t.call.sessionRun
	}
	a.publishRunComplete(t.ctx, t.call, complete)
	for _, original := range t.consumedCalls {
		outcome := complete
		outcome.RunID = original.RunID
		a.publishRunComplete(context.Background(), original, outcome)
		releaseConsumedCall(original, retryOwner, *retErr)
	}
	if t.notifyOnSuccess && flushErr == nil && complete.Error == "" && !complete.Cancelled {
		a.notifySessionFinished(t.call, t.currentSession, t.currentAssistant, t.ac)
	}
}

// run streams the active turn: dispatch → buildSystemPrompt → loadHistory
// → stream → finish.
func (t *turn) run() (*fantasy.AgentResult, error) {
	a := t.a
	agentTools, systemPrompt, err := t.buildSystemPrompt()
	if err != nil {
		return nil, err
	}
	workingDir := t.workDir
	if workingDir == "" && a.cfg != nil {
		workingDir = a.cfg.WorkingDir()
	}
	if note := a.handOverTodos(t.ctx, t.call.SessionID, t.chatModel.ModelCfg.Provider, t.chatModel.ModelCfg.Model); note != "" {
		if t.isCLI {
			t.call.todoHandover = note
		} else {
			systemPrompt += "\n\n" + note
		}
	}
	builtPrompt := systemPrompt
	if !t.isCLI {
		systemPrompt, t.promptNote, t.promptCommit = a.steady.settle(t.call.SessionID, t.currentSession.SummaryMessageID, t.currentSession.MessageCount > 0, systemPrompt)
		if !storesModelContext(t.call) {
			// A subagent report is stored without the context sent ahead
			// of it, so its note would not replay: it waits for the
			// next prompt.
			t.promptNote, t.promptCommit = "", nil
		}
	}

	msgs, err := t.loadHistory()
	if err != nil {
		return nil, err
	}
	a.memoryNotice(t.ctx, t.call.SessionID)
	overhead := approxTokenCount(systemPrompt) + approxTokenCount(t.promptPrefix) + approxTokenCount(t.call.Prompt) + int64(len(agentTools)*300)
	handoff := providerHandoff{target: t.chatModel.ModelCfg, history: msgs, dataDir: a.transcriptDataDir(), sessionID: t.call.SessionID,
		budget: handoffBytes(t.chatModel.CatwalkCfg.ContextWindow, a.historyTokenBudget(t.chatModel, overhead))}
	var history []fantasy.Message
	var files []fantasy.FilePart
	if !t.isCLI {
		// Agent CLIs take the stored messages and attachments directly in
		// cliStream. Only API models need a second copy in Fantasy's format.
		apiMsgs, err := handoff.apiHistory(t.currentSession.SummaryMessageID)
		if err != nil {
			return nil, err
		}
		history, files = a.preparePrompt(apiMsgs, t.chatModel.CatwalkCfg.Capabilities.Vision, t.chatModel.CatwalkCfg.Capabilities.Audio, t.call.Attachments...)
		trimmed := a.trimPreparedPrompt(t.call.SessionID, msgs, history, t.chatModel, overhead)
		if len(trimmed) < len(history) && systemPrompt != builtPrompt {
			// Trimming dropped older messages, maybe with updates the
			// model was told; send the prompt as it is now instead.
			systemPrompt = builtPrompt
			a.steady.rebase(t.call.SessionID, t.currentSession.SummaryMessageID, builtPrompt)
		}
		history = trimmed
	}
	agent := fantasy.NewAgent(
		t.chatModel.Model,
		fantasy.WithSystemPrompt(systemPrompt),
		fantasy.WithTools(agentTools...),
		fantasy.WithUserAgent(userAgent),
	)

	startTime := time.Now()
	a.eventPromptSent(t.call.SessionID, t.chatModel)
	a.fireTurnHook(t.genCtx, t.call, hooks.Event{Name: hooks.EventTurnStart})

	t.sanitizedToolCalls = csync.NewMap[string, bool]()
	t.completedToolCalls = csync.NewMap[string, struct{}]()
	t.answeredToolCalls = csync.NewMap[string, struct{}]()
	// Agent CLIs run their own tool loop; cliStream drives the same
	// callbacks from the CLI's events.
	stream := agent.Stream
	if t.isCLI {
		stream = a.cliStream(t.cliModel, t.call, handoff, t.chatModel.ModelCfg.ReasoningEffort, t.onCompacting, t.onActivity, func() string {
			if t.fileReview == nil {
				return ""
			}
			return t.fileReview.lastTool
		}, t.interruptOnToolCall)
	}
	streamCall := t.buildStreamCall(history, files)
	// Drop turn-setup references to full history so GC can reclaim them
	// while a long turn runs.
	msgs = nil
	handoff.history = nil
	history = nil
	stopCtx, stopWatch, stopRuleErr := watchAccountStopRule(t.genCtx, a.cfg, t.chatModel.ModelCfg, nil)
	t.stopRuleErr = stopRuleErr
	defer stopWatch()
	t.fileReview = a.startFileReview(stopCtx, t.call.SessionID, t.chatModel)
	defer t.fileReview.finish(t.ctx)
	result, err := stream(stopCtx, streamCall)
	stopWatch()
	t.syncSessionBranch()

	a.eventPromptResponded(t.call.SessionID, t.chatModel, time.Since(startTime).Truncate(time.Second))

	if t.wasInterruptedForProgress() && err == nil {
		err = context.Canceled
	}
	if blockErr := stopRuleErr(); blockErr != nil && !t.wasInterruptedForProgress() {
		err = blockErr
	}
	t.settle(err)
	if err != nil {
		return t.handleStreamError(result, err)
	}
	return t.finish(result)
}

// buildSystemPrompt snapshots the model and the tools for the turn and
// builds its system prompt.
func (t *turn) buildSystemPrompt() ([]fantasy.AgentTool, string, error) {
	a := t.a
	t.toolCallLimit = config.DefaultInterruptAfterToolCalls
	if a.cfg != nil {
		t.toolCallLimit = a.cfg.Config().Options.GetInterruptAfterToolCalls()
	}
	// Copy mutable fields under lock to avoid races with SetTools/SetModels.
	agentTools := a.callTools(t.call)
	// A chat runs on its own model, so a model picked in another chat never
	// reaches it (owner, 2026-10-24: every chat owns its model). The
	// coordinator hands in the model the call's settings came from; an
	// agent made for one model (a sub-agent's) always runs on that one.
	t.chatModel = t.call.model
	if t.chatModel.Model == nil || a.chatModels.build == nil {
		own, err := a.ChatModel(t.ctx, t.call.SessionID)
		if err != nil {
			return nil, "", err
		}
		t.chatModel = own
	}
	if chat, err := a.sessions.Get(t.ctx, t.call.SessionID); err == nil {
		t.currentSession = chat
	}
	t.workDir, t.mainBranchBefore = a.sessionWorkingDir(t.ctx, t.call.SessionID)
	if t.workDir != "" && a.cfg != nil && t.workDir != a.cfg.WorkingDir() && a.toolsForDir != nil {
		if dirTools, err := a.toolsForDir(t.ctx, t.workDir); err == nil {
			agentTools = filterToolsForChannel(dirTools, t.call.Channel, mcp.GetStates())
		}
	}
	t.cliModel, t.isCLI = t.chatModel.Model.(*cliagent.Model)
	if t.isCLI && t.cliModel != nil && t.workDir != "" {
		cmCopy := *t.cliModel
		cmCopy.Dir = t.workDir
		t.cliModel = &cmCopy
		t.chatModel.Model = t.cliModel
	}
	systemPrompt := a.systemPrompt.Get()
	if t.workDir != "" && a.cfg != nil && t.workDir != a.cfg.WorkingDir() {
		mainSlash := filepath.ToSlash(a.cfg.WorkingDir())
		workSlash := filepath.ToSlash(t.workDir)
		systemPrompt = strings.ReplaceAll(systemPrompt, "Working directory: "+mainSlash, "Working directory: "+workSlash)
	}
	systemPrompt = withCurrentSkillPolicy(systemPrompt, currentSkillPolicy(a.cfg))
	if note := memoryStatus().AgentNote(); note != "" && !t.isCLI {
		// CLI agents get the note with their turn's text instead.
		systemPrompt += "\n\n" + note
	}
	t.promptPrefix = a.promptPrefixFor(t.chatModel)
	if note := chatFolderNote(ownChatFolder(t.genCtx), parentChatFolders(t.genCtx)...); note != "" && !t.isCLI {
		// CLI agents get it with Crush's shared instructions instead.
		systemPrompt += "\n\n" + note
	}
	if !t.isCLI && a.cfg != nil && a.cfg.Config().Options != nil && a.cfg.Config().Options.DisableInstructionFiles {
		systemPrompt += "\n\n" + sharedCLIInstructions + "\n\n" + memoryInstructions(t.workDir, a.isSubAgent)
		if a.tasks != nil && !a.isSubAgent {
			systemPrompt += "\n\n" + a.tasks.instructions()
		}
	}
	var instructions strings.Builder

	for _, server := range mcp.GetStates() {
		if server.State != mcp.StateConnected {
			continue
		}
		if s := server.Client.InitializeResult().Instructions; s != "" {
			instructions.WriteString(s)
			instructions.WriteString("\n\n")
		}
	}

	if s := instructions.String(); s != "" {
		systemPrompt += "\n\n<mcp-instructions>\n" + s + "\n</mcp-instructions>"
	}

	if len(agentTools) > 0 {
		// Add Anthropic caching to the last tool.
		agentTools[len(agentTools)-1].SetProviderOptions(a.getCacheControlOptions())
	}

	if !t.isCLI {
		if kept := apiKeptSkillsText(a.sessionKeptSkills(t.ctx, t.call.SessionID, false)); kept != "" {
			systemPrompt += "\n\n" + kept
		}
	}
	return agentTools, systemPrompt, nil
}

// syncSessionBranch isolates a branch switch that happened in the main folder
// into this chat's own folder copy, follows the copy the agent itself works
// in, or records a branch switch that happened inside this chat's folder copy.
func (t *turn) syncSessionBranch() {
	a := t.a
	if a.cfg == nil || a.sessions == nil || t.call.SessionID == "" {
		return
	}
	if t.mainBranchBefore != "" {
		if wtDir, moved := a.isolateBranchSwitch(t.ctx, t.call.SessionID, t.mainBranchBefore); moved {
			t.workDir = wtDir
			t.mainBranchBefore = ""
			if t.cliModel != nil {
				t.cliModel.Dir = wtDir
			}
			return
		}
	}
	if t.followOwnWork() {
		return
	}
	if t.workDir != "" && t.workDir != a.cfg.WorkingDir() {
		if cur := gitutil.CurrentBranch(t.workDir); cur != "" && cur != t.currentSession.Branch {
			_, _ = a.sessions.SetBranch(t.ctx, t.call.SessionID, cur, t.workDir)
		}
	}
}

// followOwnWork points the chat at the copy of the project (a git worktree
// the agent made itself) where the agent last changed files or committed
// this turn, so the top bar and the next turn use it. It points the chat
// back at the main folder when the agent's newest work is there or its copy
// was deleted. Crush's own copies (the branch menu's) are left alone.
func (t *turn) followOwnWork() bool {
	a := t.a
	mainDir := a.cfg.WorkingDir()
	dataDir := a.dataDir()
	chat, err := a.sessions.Get(t.ctx, t.call.SessionID)
	if err != nil {
		return false
	}
	agentCopy := chat.WorkDir != "" && !gitutil.IsCrushCopy(dataDir, chat.WorkDir)
	if agentCopy && !gitutil.HasCheckout(chat.WorkDir) {
		_, _ = a.sessions.SetBranch(t.ctx, chat.ID, "", "")
		return true
	}
	if t.ownWork == "" {
		return false
	}
	root := gitutil.SameRepoWorktree(mainDir, t.ownWork)
	if root == "" || gitutil.IsCrushCopy(dataDir, root) {
		return false
	}
	if sameDir(root, mainDir) {
		if agentCopy {
			_, _ = a.sessions.SetBranch(t.ctx, chat.ID, "", "")
			return true
		}
		return false
	}
	if sameDir(root, chat.WorkDir) {
		return false
	}
	branch := gitutil.CurrentBranch(root)
	if branch == "" {
		return false
	}
	_, _ = a.sessions.SetBranch(t.ctx, chat.ID, branch, root)
	return true
}

// noteOwnWork remembers where a tool call of the agent's own changed a file
// or ran git commit.
func (t *turn) noteOwnWork(name, input string) {
	base := t.workDir
	if base == "" && t.a.cfg != nil {
		base = t.a.cfg.WorkingDir()
	}
	if path := cliagent.EditedFile(name, input); path != "" {
		if !filepath.IsAbs(path) {
			path = filepath.Join(base, path)
		}
		t.ownWork = filepath.Dir(path)
		return
	}
	if name != tools.BashToolName {
		return
	}
	var params tools.BashParams
	if json.Unmarshal([]byte(input), &params) != nil || params.Command == "" {
		return
	}
	start := base
	if params.WorkingDir != "" {
		if filepath.IsAbs(params.WorkingDir) {
			start = params.WorkingDir
		} else {
			start = filepath.Join(base, params.WorkingDir)
		}
	}
	if dirs := gitutil.CommitDirs(params.Command, start); len(dirs) > 0 {
		t.ownWork = dirs[len(dirs)-1]
	}
}

// sameDir compares two folders after resolving links.
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if real, err := filepath.EvalSymlinks(a); err == nil {
		a = real
	}
	if real, err := filepath.EvalSymlinks(b); err == nil {
		b = real
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// loadHistory loads the session and its messages, starts titling a new
// session, and persists the turn's user message.
func (t *turn) loadHistory() ([]message.Message, error) {
	a := t.a
	var err error
	t.currentSession, err = a.sessions.Get(t.ctx, t.call.SessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	msgs, err := a.activeHistory(t.ctx, t.call.SessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get session messages: %w", err)
	}

	// Generate title from the first real (non-shell) user prompt in the
	// background; Run must not wait on it, it can take tens of seconds.
	// A detached context lets it survive Run's cancel; CancelAll drains it
	// instead. Sub-agent sessions are titled by whoever started them.
	if !hasUserTextMessage(msgs) && !a.isSubAgent {
		titleCtx := context.WithoutCancel(t.ctx)
		a.titles.begin()
		go func() {
			defer a.titles.end()
			a.generateTitle(titleCtx, t.call.SessionID, t.call.Prompt)
		}()
	}

	// The context sent ahead of the prompt (what the host has in view and
	// the notes it left) is stored with the user message, so later
	// requests replay the same text. A continuation already sent it.
	if !t.call.userMessagesCreated {
		t.call.modelContext = hostContextPrompt(t.call.HostContext) + notesPrompt(a.takeNotes(t.call.SessionID)) + t.promptNote
	}

	// Persist each original submission exactly once, including continuations.
	if !t.call.userMessagesCreated {
		if _, err := a.createUserMessage(t.ctx, t.call, t.call.modelContext); err != nil {
			return nil, err
		}
		// A continuation stored its context before; its change waits for
		// the next prompt.
		if t.promptCommit != nil {
			t.promptCommit()
		}
	}
	t.userMsgCreated = true
	return msgs, nil
}

// buildStreamCall assembles the stream request: the prompt (or a batch of
// queued prompts), the call settings, and the turn's callbacks.
func (t *turn) buildStreamCall(history []fantasy.Message, files []fantasy.FilePart) fantasy.AgentStreamCall {
	a := t.a
	call := t.call
	// Don't send MaxOutputTokens if 0 — some providers (e.g. LM Studio) reject it
	var maxOutputTokens *int64
	if call.MaxOutputTokens > 0 {
		maxOutputTokens = &call.MaxOutputTokens
	}
	prompt := message.PromptWithTextAttachments(call.Prompt, call.Attachments)
	if prompt != "" || len(call.batch) == 0 {
		prompt = call.modelContext + prompt
	}
	if len(call.batch) > 0 && !t.isCLI && !call.NotRecallable {
		for i, original := range call.batch {
			_, originalFiles := a.preparePrompt(nil, t.chatModel.CatwalkCfg.Capabilities.Vision, t.chatModel.CatwalkCfg.Capabilities.Audio, original.Attachments...)
			parts := []fantasy.MessagePart{}
			text := message.PromptWithTextAttachments(original.Prompt, original.Attachments)
			if i == 0 {
				// The context goes once, ahead of the first prompt.
				text = call.modelContext + text
			}
			if text != "" {
				parts = append(parts, fantasy.TextPart{Text: text})
			}
			parts = append(parts, filesAsParts(originalFiles)...)
			history = append(history, fantasy.Message{Role: fantasy.MessageRoleUser, Content: parts})
		}
		prompt, files = "", nil
	}
	if prompt == "" && len(files) > 0 && !t.isCLI {
		// Fantasy refuses files without a prompt, so an image-only
		// message goes in as its own user message.
		history = append(history, fantasy.Message{Role: fantasy.MessageRoleUser, Content: filesAsParts(files)})
		files = nil
	}
	var toolChoice *fantasy.ToolChoice
	if call.reportOnly {
		none := fantasy.ToolChoiceNone
		toolChoice = &none
	}
	return fantasy.AgentStreamCall{
		Prompt:           prompt,
		Files:            files,
		Messages:         history,
		Headers:          sessionHeaders(call.SessionID),
		ProviderOptions:  call.ProviderOptions,
		MaxOutputTokens:  maxOutputTokens,
		ToolChoice:       toolChoice,
		TopP:             call.TopP,
		Temperature:      call.Temperature,
		PresencePenalty:  call.PresencePenalty,
		TopK:             call.TopK,
		FrequencyPenalty: call.FrequencyPenalty,
		PrepareStep:      t.prepareStep,
		OnReasoningStart: t.onReasoningStart,
		OnReasoningDelta: t.onReasoningDelta,
		OnReasoningEnd:   t.onReasoningEnd,
		OnTextDelta:      t.onTextDelta,
		OnToolInputStart: t.onToolInputStart,
		OnRetry:          t.onRetry,
		OnAuthRefresh:    call.OnAuthRefresh,
		ModelProvider:    t.modelProvider,
		OnToolCall:       t.onToolCall,
		OnToolResult:     t.onToolResult,
		OnStepFinish:     t.onStepFinish,
		StopWhen: []fantasy.StopCondition{
			t.shouldAutoSummarize,
			func(steps []fantasy.StepResult) bool {
				return hasRepeatedToolCalls(steps, loopDetectionWindowSize, loopDetectionMaxRepeats)
			},
		},
	}
}
