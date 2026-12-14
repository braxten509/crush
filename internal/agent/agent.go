// Package agent is the core orchestration layer for Crush AI agents.
//
// It provides session-based AI agent functionality for managing
// conversations, tool execution, and message handling. It coordinates
// interactions between language models, messages, sessions, and tools while
// handling features like automatic summarization, queuing, and token
// management.
package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/vercel"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/gitutil"
	"github.com/charmbracelet/crush/internal/hooks"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/version"
)

const (
	DefaultSessionName = "Untitled Session"
)

var userAgent = fmt.Sprintf("Charm-Crush/%s (https://charm.land/crush)", version.Version)

type SessionAgentCall struct {
	// batch retains the original submissions of an atomic queue drain. The
	// outer call supplies turn settings; identities and attachments stay here.
	batch               []SessionAgentCall
	userMessagesCreated bool
	questionMessageID   string
	// batchReservation keeps the drain-to-Run handoff busy, so a newer
	// submission cannot overtake the batch before its Run is scheduled.
	batchReservation *activeCancel
	// onQueuedInput transfers confirmed native steering into this turn's
	// completion ownership. Unconfirmed input remains owned by the queue.
	onQueuedInput func([]SessionAgentCall)
	// todoHandover is the last model's to-do list, handed to an agent CLI
	// with the prompt after a model switch cleared it.
	todoHandover string
	// modelContext is what the model reads ahead of the prompt this turn:
	// the host application's view and the notes taken since the last turn.
	// An agent CLI gets it with its turn's text.
	modelContext string

	SessionID     string
	SubmissionID  string
	NotRecallable bool
	// RunID, when non-empty, is the caller-supplied correlator that
	// gets echoed back on the notify.RunComplete event emitted for
	// this turn. It is preserved when the call is enqueued behind a
	// busy session so the queued turn's terminal event is still
	// recognisable to the original caller. Callers that need a
	// reliable completion contract (e.g. `crush run` against a
	// session that may be busy) MUST set it; SessionID alone is
	// ambiguous when concurrent turns share the same session.
	RunID             string
	Channel           string
	HiddenUserMessage bool
	// FallbackContinue marks the "continue" the fallback order sends after
	// moving the chat to another model (TextContent.Fallback).
	FallbackContinue bool
	// ProgressUpdateRequired marks Crush's hidden nudge. The agent must
	// produce visible text before another tool call can run.
	ProgressUpdateRequired bool
	// ProgressStops counts the times Crush has stopped the agent for a
	// progress update since it last wrote something the user can see. At
	// maxProgressStops it is not stopped again, so a model whose updates
	// come back empty can't be stopped over and over.
	ProgressStops int
	// CLIContinue shows a reply the agent CLI started on its own between
	// turns instead of sending Prompt (cliagent.Turn.Continue).
	CLIContinue bool
	// CheckIn marks an automatic background-work progress check-in. While
	// one sits unread in the queue, a newer check-in replaces it instead of
	// stacking copies behind a busy turn.
	CheckIn bool
	// QueueOnly delivers the call only into an active turn; on an idle
	// session Run returns ErrSessionIdle instead of starting one.
	QueueOnly bool
	Prompt    string
	// Report is a subagent report this call delivers. It is written to
	// the transcript only when delivered, so it lands where the model
	// reads it. Prompt is still what the model reads for it.
	Report           *message.SubAgentReport
	ProviderOptions  fantasy.ProviderOptions
	Attachments      []message.Attachment
	MaxOutputTokens  int64
	Temperature      *float64
	TopP             *float64
	TopK             *int64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	NonInteractive   bool

	// HostContext is what the host application had in view when the
	// prompt was sent. The model reads it ahead of this prompt, and it is
	// kept with the prompt's message so later requests replay the same
	// text.
	HostContext proto.HostContext
	// reportOnly disables tool use during a bounded subagent report recovery.
	reportOnly bool
	// report, when set, receives the result of the turn that finally ends
	// this call: a later continuation when the session was summarized with
	// work left, or the queued turn when the session was busy.
	report *reportBox
	// sessionRun follows a headless prompt through the queue, even when
	// the active turn that drains it started outside that session owner.
	sessionRun              *sessionRun
	queuedSessionRunRelease func(error)
	fallbackMoves           int
	fallbackStartModel      config.SelectedModel
	// model is the chat's model the call's settings were built from, so
	// the turn runs on exactly it; unset, the turn looks the chat's up.
	model Model
	// OnComplete, when non-nil, replaces the default RunComplete
	// publish path: the inner Run hands the terminal payload to this
	// callback instead of emitting it on the RunComplete broker. The
	// coordinator uses this hook to coalesce the unauthorized →
	// re-auth → retry chain into a single user-visible terminal
	// event, so non-interactive clients (e.g. `crush run`) don't
	// exit on a stale failed-attempt RunComplete before the
	// successful retry. It is intentionally stripped when queueing
	// a busy-session call (see Run): the originating
	// coordinator.Run has long returned by the time the queued
	// recursion drains, so falling back to the default broker
	// publish keeps the event visible to subscribers. A sessionRun's
	// callback is retained because its owner waits through queue dispatch.
	OnComplete func(notify.RunComplete)
	// Accepted, when non-nil, is the accept reservation taken by
	// BeginAccepted before the call was dispatched onto a goroutine
	// (the client/server fire-and-forget path). Run consumes it under
	// dispatchMu[SessionID] once the accepted -> (cancel-on-entry |
	// queued | active) transition has been chosen. When nil
	// (in-process / local callers like AppWorkspace), behavior is
	// unchanged and no accept tracking applies.
	Accepted *AcceptedRun
	// acceptSeq carries the accept sequence of the handle that produced
	// this call after it has been enqueued and its Accepted handle
	// stripped. The queue-drain paths compare it against a session's
	// cancel mark so a follow-up queued before a cancel is dropped while
	// one queued after the cancel survives. 0 means untracked (an
	// in-process enqueue with no accept reservation), which the drain
	// paths treat as covered by any present mark, preserving the
	// pre-sequence behavior.
	acceptSeq uint64
	// queueOrder retains acceptance order when dispatch goroutines arrive out of order.
	queueOrder uint64
	handoff    *queueHandoff
	// OnAuthRefresh, when non-nil, is called by fantasy when a stream
	// fails with an authentication error (HTTP 401). The callback should
	// refresh credentials and return nil on success, in which case
	// fantasy retries the stream transparently. Returning an error
	// surfaces the original auth error without retry.
	OnAuthRefresh func(ctx context.Context, err *fantasy.ProviderError) error
	// channelMeta holds the attributes of the <channel> element a
	// channel-originated turn was started with, parsed once at Run
	// entry. It survives the auto-summarize continuation, whose Prompt
	// is rewritten and no longer carries the element, so the reply
	// target is not lost when a long channel turn is summarized.
	channelMeta map[string]string
}

// ErrSessionIdle is returned for a QueueOnly call when no turn is active.
var ErrSessionIdle = errors.New("session is idle")

type SessionAgent interface {
	Run(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)
	BeginAccepted(sessionID string) *AcceptedRun
	// SetHelperModel sets the helper model (titles, branch summaries).
	SetHelperModel(helper Model)
	SetTools(tools []fantasy.AgentTool)
	SetSystemPrompt(systemPrompt string)
	Cancel(sessionID string)
	Interrupt(sessionID string)
	CancelAll()
	IsSessionBusy(sessionID string) bool
	IsBusy() bool
	// ListSettledMessages reads a session's transcript, first settling any
	// tool calls a dead process left without a reply.
	ListSettledMessages(ctx context.Context, sessionID string) ([]message.Message, error)
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	RecallQueuedPrompt(sessionID string) *message.QueuedPrompt
	// AddNote keeps text for the session's next prompt.
	AddNote(sessionID, text string)
	Summarize(context.Context, string, fantasy.ProviderOptions, func(context.Context, *fantasy.ProviderError) error) error
	// ChatModel is the model the chat runs on: its own (owner, 2026-10-24:
	// every chat owns its model).
	ChatModel(ctx context.Context, sessionID string) (Model, error)
	// ForgetChatModels drops the chats' built models, so the next request
	// builds them again with fresh credentials.
	ForgetChatModels()
	GenerateTitle(ctx context.Context, sessionID, userPrompt string)
}

type Model struct {
	Model      fantasy.LanguageModel
	CatwalkCfg catwalk.Model
	ModelCfg   config.SelectedModel
	FlatRate   bool
	// OAuth is true when the provider signs in by OAuth, so a rejected
	// credential calls for a new sign-in rather than a config change.
	OAuth bool
	// ProviderName is the provider's display name, such as "GitHub Copilot".
	ProviderName string
}

// activeCancel wraps a context.CancelFunc with a unique pointer identity.
// The pointer is used for compare-and-delete in the dispatch completion path:
// when a finishing run's deferred cleanup fires, it must only remove its own
// entry — not a newer run's entry that was installed in the window between
// the explicit Del and the function return.
type activeCancel struct {
	cancel context.CancelFunc
	// turnID is the running turn's id; empty for a batch reservation.
	turnID string
}

type sessionAgent struct {
	handleQueuedAccountError           func(context.Context, string, config.SelectedModel, error) bool
	handleQueuedNonInteractiveFallback func(context.Context, string, config.SelectedModel, config.SelectedModel, error) (SessionAgentCall, bool)
	// steady keeps each API chat's system prompt steady (steady_prompt.go).
	steady steadyPrompts

	// model is the one model of an agent made for one model (a subagent's
	// helper run); the chat agents have none, as every chat owns its model
	// (owner, 2026-10-24: no shared model anywhere).
	model *csync.Value[Model]
	// helperModel writes titles and branch summaries.
	helperModel        *csync.Value[Model]
	systemPromptPrefix *csync.Value[string]
	systemPrompt       *csync.Value[string]
	tools              *csync.Slice[fantasy.AgentTool]

	isSubAgent bool
	tasks      *taskHub
	sessions   session.Service
	messages   message.Service
	// cfg backs channel reply routing (config lookup + MCP tool
	// invocation). Nil in tests and subagents that never see channel
	// turns; sendChannelReply treats nil as "routing disabled".
	cfg                  *config.ConfigStore
	disableAutoSummarize bool
	// permissions answers whether the user is being asked about tool
	// calls at all. Nil in tests and anywhere that never needs to know.
	permissions permission.Service
	notify      pubsub.Publisher[notify.Notification]
	runComplete pubsub.Publisher[notify.RunComplete]
	// hooks runs lifecycle hooks for turns and compaction. Nil runs none.
	hooks *hooks.Runner

	// notes are what the host told the agent since its last turn, by
	// session, to add to the next prompt. They are not chat messages.
	notes *csync.Map[string, []string]
	// titles tracks in-flight title generation so CancelAll can drain it.
	titles *titleTracker

	// sessionScheduler queues and dispatches the session's runs.
	sessionScheduler

	// chatModels builds the model a chat runs on (session.ModelChoice) and
	// keeps the ones already built, so a turn on a chat's own model never
	// rebuilds it twice (owner, 2026-10-23: a model picked in one chat must
	// not reach another).
	chatModels   chatModelCache
	newChatModel func() (config.SelectedModel, bool)
	toolsForDir  func(ctx context.Context, workingDir string) ([]fantasy.AgentTool, error)
}

// chatModelBuilder builds a model from a chat's saved choice.
type chatModelBuilder func(ctx context.Context, selection config.SelectedModel) (Model, error)

// chatModelCache holds the models built for chats' own choices.
type chatModelCache struct {
	mu    sync.Mutex
	build chatModelBuilder
	byKey map[string]Model
	// gen is the coordinator's credential generation, shared by every agent
	// it builds, sub-agents made for one task or dispatch included. A change
	// since seen means a sign-in, key or provider changed, so every kept
	// build is stale. Nil for agents no coordinator made.
	gen  *atomic.Uint64
	seen uint64
}

// dropStaleLocked forgets every build made before the latest credential
// change. The caller holds mu.
func (c *chatModelCache) dropStaleLocked() {
	if c.gen == nil {
		return
	}
	if g := c.gen.Load(); g != c.seen {
		clear(c.byKey)
		c.seen = g
	}
}

type SessionAgentOptions struct {
	handleQueuedAccountError           func(context.Context, string, config.SelectedModel, error) bool
	handleQueuedNonInteractiveFallback func(context.Context, string, config.SelectedModel, config.SelectedModel, error) (SessionAgentCall, bool)
	// Model is the one model of an agent made for one model (ModelFor nil).
	Model Model
	// HelperModel writes titles and branch summaries.
	HelperModel        Model
	SystemPromptPrefix string
	SystemPrompt       string
	IsSubAgent         bool
	// Tasks lets the session's agent CLI spawn background subagents.
	Tasks                *taskHub
	DisableAutoSummarize bool
	Sessions             session.Service
	Messages             message.Service
	// Permissions tells the agent whether tool calls are put in front of
	// the user. Nil means they are.
	Permissions permission.Service
	Cfg         *config.ConfigStore
	Tools       []fantasy.AgentTool
	Notify      pubsub.Publisher[notify.Notification]
	RunComplete pubsub.Publisher[notify.RunComplete]
	// Hooks runs lifecycle hooks for turns and compaction. Nil runs none.
	Hooks *hooks.Runner
	// ModelFor builds the model a chat runs on from its saved choice. Nil
	// makes an agent for one model (a subagent's), which every chat it
	// runs uses.
	ModelFor chatModelBuilder
	// NewChatModel is the model a chat that has none starts on (the last
	// pick); it is saved with the chat.
	NewChatModel func() (config.SelectedModel, bool)
	// ToolsForDir builds the agent's tools rooted in a chat's branch folder copy.
	ToolsForDir func(ctx context.Context, workingDir string) ([]fantasy.AgentTool, error)
	// titles is shared by a coordinator's agents so one drain covers all.
	titles *titleTracker
	// modelsGen is the coordinator's credential generation: when it moves,
	// the agent builds its chats' models again (see chatModelCache.gen).
	modelsGen *atomic.Uint64
}

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
	a := &sessionAgent{
		handleQueuedAccountError:           opts.handleQueuedAccountError,
		handleQueuedNonInteractiveFallback: opts.handleQueuedNonInteractiveFallback,

		model:                csync.NewValue(opts.Model),
		helperModel:          csync.NewValue(opts.HelperModel),
		systemPromptPrefix:   csync.NewValue(opts.SystemPromptPrefix),
		systemPrompt:         csync.NewValue(opts.SystemPrompt),
		isSubAgent:           opts.IsSubAgent,
		tasks:                opts.Tasks,
		sessions:             opts.Sessions,
		messages:             opts.Messages,
		cfg:                  opts.Cfg,
		disableAutoSummarize: opts.DisableAutoSummarize,
		tools:                csync.NewSliceFrom(opts.Tools),
		permissions:          opts.Permissions,
		notify:               opts.Notify,
		runComplete:          opts.RunComplete,
		hooks:                opts.Hooks,
		notes:                csync.NewMap[string, []string](),
		titles:               cmp.Or(opts.titles, new(titleTracker)),
		chatModels:           chatModelCache{build: opts.ModelFor, byKey: map[string]Model{}, gen: opts.modelsGen},
		newChatModel:         opts.NewChatModel,
		toolsForDir:          opts.ToolsForDir,
	}
	if opts.modelsGen != nil {
		a.chatModels.seen = opts.modelsGen.Load()
	}
	a.sessionScheduler = newSessionScheduler(a)
	return a
}

// AcceptedRun owns exactly one accept reservation taken by
// BeginAccepted. It is the only carrier of accept-state across the
// backend.runAgent / Coordinator.Run / sessionAgent.Run layers: a
// counter > 0 means a dispatched prompt is in flight and has not yet
// completed the dispatch handoff in Run. Close is the only way to
// release the reservation and is idempotent.
type AcceptedRun struct {
	sched             *sessionScheduler
	sessionID         string
	questionMessageID string
	// seq is the monotonic accept sequence stamped by BeginAccepted. A
	// cancel covers this handle iff seq is at or below the session's
	// cancel mark, so a handle accepted after a cancel (higher seq) is
	// never poisoned by it.
	seq  uint64
	done atomic.Bool
	// followUp is fixed at acceptance, before backend scheduling/model setup.
	followUp bool
	canceled atomic.Bool
	// handoff is assigned under dispatchMu and acceptedMu; pending is released by Close.
	handoff *queueHandoff
}

// Close decrements the accept counter for this reservation. It is safe
// to call multiple times; only the first call has effect.
func (r *AcceptedRun) Close() {
	if r == nil {
		return
	}
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	r.sched.endAccepted(r)
}

// SessionID exposes the session this reservation is for so the run path
// can use it without an extra parameter.
func (r *AcceptedRun) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// Use the same configured/discovered routing as sendChannelReply. When no
// route is known, equal metadata is the conservative scope boundary.
func sameQueuedChannelRoute(reply *config.MCPChannelReply, first, next map[string]string) bool {
	if reply != nil {
		firstTool, firstArgs, firstOK := resolveChannelReply(reply, first, "")
		nextTool, nextArgs, nextOK := resolveChannelReply(reply, next, "")
		if firstOK || nextOK {
			return firstOK && nextOK && firstTool == nextTool && maps.Equal(firstArgs, nextArgs)
		}
	}
	return maps.Equal(first, next)
}

// sharedBatchOwner preserves cancellation for a batch belonging to one
// headless session. Mixed owners keep their individual completion leases.
func sharedBatchOwner(calls []SessionAgentCall) *sessionRun {
	owner := calls[0].sessionRun
	for _, call := range calls[1:] {
		if call.sessionRun != owner {
			return nil
		}
	}
	return owner
}

func (call SessionAgentCall) originalCalls() []SessionAgentCall {
	if len(call.batch) > 0 {
		return call.batch
	}
	return []SessionAgentCall{call}
}

// releaseQueuedCall releases every original headless lifetime reservation,
// including originals carried through a summary continuation.
func releaseQueuedCall(call SessionAgentCall, err error) {
	if len(call.batch) > 0 {
		for _, original := range call.batch {
			releaseQueuedCall(original, err)
		}
		return
	}
	if call.queuedSessionRunRelease != nil {
		call.queuedSessionRunRelease(err)
	}
}

// releaseConsumedCall releases queued headless reservations folded into a turn.
// When owner is non-nil (a turn whose caller owns that sessionRun and will
// release it with the final outcome after any fallback retries), consumed calls
// sharing owner release their count without stamping a transient error onto it.
func releaseConsumedCall(call SessionAgentCall, owner *sessionRun, err error) {
	if len(call.batch) > 0 {
		for _, original := range call.batch {
			releaseConsumedCall(original, owner, err)
		}
		return
	}
	if call.queuedSessionRunRelease != nil {
		if owner != nil && call.sessionRun == owner {
			call.queuedSessionRunRelease(nil)
		} else {
			call.queuedSessionRunRelease(err)
		}
	}
}

// fillReports gives every original call's report box the result of the turn
// that ended it.
func fillReports(call SessionAgentCall, result *fantasy.AgentResult, err error) {
	for _, original := range call.batch {
		fillReports(original, result, err)
	}
	call.report.fill(result, err)
}

// persistCanceledTurn writes the user/assistant records for a turn that
// was canceled before (or just as) streaming would have produced them.
// It creates the user message only when it was not already created by an
// earlier createUserMessage call (userMsgCreated), then writes an
// assistant message with FinishReasonCanceled. Both writes use
// context.WithoutCancel(ctx) so workspace shutdown (which cancels the run
// context) can't drop them.
func (a *sessionAgent) persistCanceledTurn(ctx context.Context, call SessionAgentCall, userMsgCreated bool) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if !userMsgCreated {
		if _, err := a.createUserMessage(writeCtx, call, ""); err != nil {
			return err
		}
	}
	chatModel := a.turnModel(writeCtx, call.SessionID)
	assistant, err := a.messages.Create(writeCtx, call.SessionID, message.CreateMessageParams{
		Role:     message.Assistant,
		Parts:    []message.ContentPart{},
		Model:    chatModel.ModelCfg.Model,
		Provider: chatModel.ModelCfg.Provider,
	})
	if err != nil {
		return err
	}
	assistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
	return a.messages.Update(writeCtx, assistant)
}

// publishRunComplete emits the authoritative terminal event for a turn.
// It honors the per-call OnComplete hook when set (so the coordinator can
// coalesce retries) and otherwise falls back to the RunComplete broker.
// ctx is used only for the bounded-blocking must-deliver publish; the
// terminal payload is supplied by the caller. This is the single emit path
// shared by the streaming defer and the cancel-on-entry early return so a
// caller waiting on RunComplete (e.g. `crush run` with a RunID) always
// observes exactly one terminal event regardless of which Run branch ends
// the turn.
func (a *sessionAgent) publishRunComplete(ctx context.Context, call SessionAgentCall, complete notify.RunComplete) {
	if len(call.batch) > 0 {
		for _, original := range call.batch {
			outcome := complete
			outcome.RunID = original.RunID
			a.publishRunComplete(context.Background(), original, outcome)
		}
		return
	}
	complete.SubmissionID = call.SubmissionID
	if call.OnComplete != nil {
		call.OnComplete(complete)
		return
	}
	if run := sessionRunFromContext(ctx, call.SessionID); run != nil {
		run.record(complete)
		return
	}
	if a.runComplete == nil {
		return
	}
	a.runComplete.PublishMustDeliver(ctx, pubsub.UpdatedEvent, complete)
}

// recordDroppedReport writes a subagent report whose queued call was
// dropped without running into the transcript, where the model reads it on
// its next turn, so cancelling a turn never loses one.
func (a *sessionAgent) recordDroppedReport(ctx context.Context, call SessionAgentCall) {
	if call.Report == nil {
		return
	}
	if _, err := a.createUserMessage(ctx, call, ""); err != nil {
		slog.Error("Failed to record a dropped subagent report", "session_id", call.SessionID, "error", err)
	}
}

// notifySessionFinished runs after the final message flush. Only a normal,
// nonempty main-session answer can finish the user's work. Child sessions
// and turns with running helpers or background commands never generate a
// completion alert. Queued, accepted, interrupting, and active turns also
// keep the session unfinished.
func (a *sessionAgent) notifySessionFinished(call SessionAgentCall, sess session.Session, assistant *message.Message, finished ...*activeCancel) {
	if a.notify == nil || a.isSubAgent || sess.ParentSessionID != "" || call.NonInteractive {
		return
	}
	if a.tasks.hasRunning(call.SessionID) || cliBackgroundRunning(call.SessionID) {
		return
	}
	if assistant == nil || assistant.Role != message.Assistant || assistant.IsSummaryMessage || assistant.IsCompacting || assistant.FinishReason() != message.FinishReasonEndTurn {
		return
	}
	text := assistant.Content()
	if text.Hidden || (strings.TrimSpace(text.String()) == "" && len(assistant.ImageURLContent()) == 0 && len(assistant.BinaryContent()) == 0) {
		return
	}
	mu := a.sessionMu(call.SessionID)
	mu.Lock()
	defer mu.Unlock()
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	accepted, _ := a.acceptedRuns.Get(call.SessionID)
	queued, _ := a.messageQueue.Get(call.SessionID)
	active, _ := a.activeRequests.Get(call.SessionID)
	if len(finished) > 0 && active == finished[0] {
		active = nil // this turn has flushed and published its terminal event
	}
	_, interrupting := a.interrupting.Get(call.SessionID)
	if active != nil || interrupting || accepted > 0 || len(queued) > 0 {
		return
	}
	a.saveCompletionCredits(assistant)
	a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
		SessionID:    call.SessionID,
		SessionTitle: sess.Title,
		Type:         notify.TypeAgentFinished,
		RunID:        call.RunID,
	})
}

// ValidateCall performs the cheap structural validation that
// sessionAgent.Run requires before a call can be dispatched: a call must
// carry either a non-empty prompt or an attachment, and it must name a
// session. It is exported so callers that accept a run before dispatching it
// (e.g. backend.SendMessage) can apply the same checks and keep the error
// contract consistent.
func ValidateCall(call SessionAgentCall) error {
	if call.Prompt == "" && len(call.Attachments) == 0 {
		return ErrEmptyPrompt
	}
	if call.SessionID == "" {
		return ErrSessionMissing
	}
	return nil
}

func (a *sessionAgent) getCacheControlOptions() fantasy.ProviderOptions {
	if t, _ := strconv.ParseBool(os.Getenv("CRUSH_DISABLE_ANTHROPIC_CACHE")); t {
		return fantasy.ProviderOptions{}
	}
	return fantasy.ProviderOptions{
		anthropic.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		bedrock.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		vercel.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
	}
}

// sessionHeaders returns the HTTP headers we use for cache affinity on
// every LLM request for a given session.
//
// We use the session hash is used instead of the raw UUID so the header
// value is deterministic and opaque.
func sessionHeaders(sessionID string) map[string]string {
	hash := session.HashID(sessionID)
	return map[string]string{
		"x-session-id":       hash,
		"x-session-affinity": hash,
	}
}

func (a *sessionAgent) SetHelperModel(helper Model) {
	a.helperModel.Set(helper)
}

// modelForChat returns the model a chat runs on: the one saved with the
// chat. Built once per choice and kept, so a chat's own model costs nothing
// after its first turn.
func (a *sessionAgent) modelForChat(choice session.ModelChoice) (Model, bool) {
	if len(choice) == 0 || a.chatModels.build == nil {
		return Model{}, false
	}
	var selection config.SelectedModel
	if err := json.Unmarshal(choice, &selection); err != nil || selection.Provider == "" || selection.Model == "" {
		slog.Warn("Could not read the chat's own model", "error", err)
		return Model{}, false
	}
	selection = knownAccount(a.cfg, selection)
	// The whole choice is the key: another account, FAST or Ultracode on the
	// same model runs elsewhere, so it gets its own build (owner, 2026-10-23).
	keyJSON, _ := json.Marshal(selection)
	key := string(keyJSON)
	if a.cfg != nil {
		if cfg := a.cfg.Config(); cfg != nil && cfg.UsesTrustedRouter(selection.Provider) {
			key += "\n" + cfg.TrustedRouterPins[selection.Provider+":"+selection.Model]
		}
	}
	a.chatModels.mu.Lock()
	a.chatModels.dropStaleLocked()
	if built, ok := a.chatModels.byKey[key]; ok {
		a.chatModels.mu.Unlock()
		return built, true
	}
	builtUnder := a.chatModels.seen
	a.chatModels.mu.Unlock()
	built, err := a.chatModels.build(context.Background(), selection)
	if err != nil {
		slog.Warn("Could not build the chat's own model", "provider", selection.Provider, "model", selection.Model, "error", err)
		return Model{}, false
	}
	a.chatModels.mu.Lock()
	a.chatModels.dropStaleLocked()
	// A build that raced a credential change may hold the old credential:
	// it serves this request but is not kept for the next one.
	if a.chatModels.seen == builtUnder {
		a.chatModels.byKey[key] = built
	}
	a.chatModels.mu.Unlock()
	return built, true
}

// ChatModel is the model the chat runs on: the one saved with it. A chat
// that has none (made by an older app) starts on the last pick, which is
// saved with it, so it owns that model from then on. An agent made for one
// model (a subagent's) runs every chat on that model.
func (a *sessionAgent) ChatModel(ctx context.Context, sessionID string) (Model, error) {
	if a.chatModels.build == nil {
		if one := a.model.Get(); one.Model != nil {
			return one, nil
		}
		return Model{}, errChatHasNoModel
	}
	// A chat that can't be read (it may be made later in the run) has no
	// model yet: it runs on the new chat's, with nothing to save it with.
	var choice session.ModelChoice
	chat, readErr := a.sessions.Get(ctx, sessionID)
	if readErr == nil {
		choice = chat.Model
	}
	if len(choice) == 0 && a.newChatModel != nil {
		if m, ok := a.newChatModel(); ok {
			if data, err := json.Marshal(m); err == nil {
				choice = data
				if readErr == nil {
					if _, err := a.sessions.SetModel(ctx, sessionID, choice); err != nil {
						slog.Warn("Could not save the chat's model", "session_id", sessionID, "error", err)
					}
				}
			}
		}
	}
	if own, ok := a.modelForChat(choice); ok {
		return own, nil
	}
	if len(choice) == 0 {
		return Model{}, errChatHasNoModel
	}
	// Preserve the route on failure so title and summary work cannot
	// accidentally hand protected content to a helper.
	var failed config.SelectedModel
	_ = json.Unmarshal(choice, &failed)
	return Model{ModelCfg: failed}, fmt.Errorf("the chat's model could not be built")
}

// turnModel is the chat's model for work outside a turn's own snapshot (a
// summary, a canceled turn's record); empty when the chat has none.
func (a *sessionAgent) turnModel(ctx context.Context, sessionID string) Model {
	m, err := a.ChatModel(ctx, sessionID)
	if err != nil {
		slog.Warn("Could not read the chat's model", "session_id", sessionID, "error", err)
		return Model{}
	}
	return m
}

// promptPrefixFor is the system prompt prefix the model's provider asks
// for (an OAuth login may need one), not the one of another chat's.
func (a *sessionAgent) promptPrefixFor(m Model) string {
	if a.cfg == nil || a.chatModels.build == nil || m.ModelCfg.Provider == "" {
		return a.systemPromptPrefix.Get()
	}
	if p, ok := a.cfg.Config().Providers.Get(m.ModelCfg.Provider); ok {
		return p.SystemPromptPrefix
	}
	return ""
}

// knownAccount runs a model whose added account was since removed on the
// tool's own login; the chat keeps its saved choice.
func knownAccount(store *config.ConfigStore, m config.SelectedModel) config.SelectedModel {
	if m.Account == "" || store == nil || store.Config() == nil || store.Config().Options == nil {
		return m
	}
	for _, acct := range store.Config().Options.Accounts {
		if acct.ID == m.Account {
			return m
		}
	}
	m.Account = ""
	return m
}

// ForgetChatModels drops the built chat models: a refreshed sign-in or key
// is only in a model built after it.
func (a *sessionAgent) ForgetChatModels() {
	a.chatModels.mu.Lock()
	clear(a.chatModels.byKey)
	a.chatModels.mu.Unlock()
}

// AddNote keeps text for the session's next prompt, which the agent reads
// with it. Nothing runs and nothing is shown in the chat.
func (a *sessionAgent) AddNote(sessionID, text string) {
	if text == "" {
		return
	}
	existing, _ := a.notes.Get(sessionID)
	a.notes.Set(sessionID, append(existing, text))
}

// takeNotes returns and forgets the session's notes, for the prompt about to run.
func (a *sessionAgent) takeNotes(sessionID string) []string {
	notes, _ := a.notes.Get(sessionID)
	a.notes.Del(sessionID)
	return notes
}

// CancelAll cancels every run and waits, up to 5s in total, for the runs
// and any in-flight title generation to finish writing.
func (a *sessionAgent) CancelAll() {
	deadline := time.Now().Add(5 * time.Second)
	a.cancelAllUntil(deadline)
	if !a.titles.wait(time.Until(deadline)) {
		slog.Warn("Gave up waiting for session title generation to finish")
	}
}

func (a *sessionAgent) SetTools(tools []fantasy.AgentTool) {
	a.tools.SetSlice(tools)
}

func (a *sessionAgent) SetSystemPrompt(systemPrompt string) {
	a.systemPrompt.Set(systemPrompt)
}

// sessionWorkingDir returns the folder a chat runs in (its own branch folder
// copy when set, recreating it if it was cleaned up on close, or the main
// project folder) and the main folder's branch before the turn when the chat
// is running directly in the main folder.
func (a *sessionAgent) sessionWorkingDir(ctx context.Context, sessionID string) (string, string) {
	if a.cfg == nil {
		return "", ""
	}
	mainDir := a.cfg.WorkingDir()
	dataDir := a.dataDir()
	if a.sessions == nil || sessionID == "" {
		return mainDir, gitutil.CurrentBranch(mainDir)
	}
	curID := sessionID
	for range 8 {
		chat, err := a.sessions.Get(ctx, curID)
		if err != nil {
			break
		}
		if chat.Branch != "" && chat.WorkDir != "" && !gitutil.IsCrushCopy(dataDir, chat.WorkDir) && !gitutil.HasCheckout(chat.WorkDir) {
			// The agent's own copy was deleted: back to the main folder.
			_, _ = a.sessions.SetBranch(ctx, curID, "", "")
			break
		}
		if chat.Branch != "" && dataDir != "" {
			wtDir, actual := gitutil.EnsureChatWorktree(mainDir, dataDir, curID, chat.Branch, chat.WorkDir)
			if wtDir != "" && wtDir != mainDir {
				if wtDir != chat.WorkDir || (actual != "" && actual != chat.Branch) {
					_, _ = a.sessions.SetBranch(ctx, curID, cmp.Or(actual, chat.Branch), wtDir)
				}
				return wtDir, ""
			}
			break
		}
		if chat.ParentSessionID == "" {
			break
		}
		curID = chat.ParentSessionID
	}
	return mainDir, gitutil.CurrentBranch(mainDir)
}

// dataDir is Crush's data folder for the project ("" when unknown).
func (a *sessionAgent) dataDir() string {
	if a.cfg == nil || a.cfg.Config() == nil || a.cfg.Config().Options == nil {
		return ""
	}
	return a.cfg.Config().Options.DataDirectory
}

// isolateBranchSwitch moves a branch switch that an agent performed in the
// main folder into sessionID's own folder copy and restores the main folder's
// previous branch so other chats in the folder do not change branch.
func (a *sessionAgent) isolateBranchSwitch(ctx context.Context, sessionID, mainBranchBefore string) (string, bool) {
	if a.cfg == nil || a.sessions == nil || sessionID == "" || mainBranchBefore == "" {
		return "", false
	}
	mainDir := a.cfg.WorkingDir()
	dataDir := a.dataDir()
	if dataDir == "" {
		return "", false
	}
	newBranch, wtDir, moved := gitutil.IsolateMainBranchSwitch(mainDir, dataDir, sessionID, mainBranchBefore)
	if !moved {
		return "", false
	}
	_, _ = a.sessions.SetBranch(ctx, sessionID, newBranch, wtDir)
	return wtDir, true
}

func providerRetryLogFields(err *fantasy.ProviderError, delay time.Duration) []any {
	fields := []any{
		"retry_delay", delay.String(),
	}
	if err == nil {
		return fields
	}
	fields = append(fields, "status_code", err.StatusCode)
	if err.Title != "" {
		fields = append(fields, "title", err.Title)
	}
	if err.Message != "" {
		fields = append(fields, "message", err.Message)
	}
	return fields
}

// sanitizeToolInput validates tool call JSON from the provider.
// Malformed input is replaced with an empty object to prevent
// stuck conversations from truncated or malformed model output.
// The second return value indicates whether sanitization occurred.
func sanitizeToolInput(toolName, toolCallID, input string) (string, bool) {
	if !json.Valid([]byte(input)) {
		slog.Warn(
			"Malformed tool call JSON from provider, replacing with empty object",
			"tool", toolName,
			"id", toolCallID,
			"input_len", len(input),
		)
		return "{}", true
	}
	return input, false
}
