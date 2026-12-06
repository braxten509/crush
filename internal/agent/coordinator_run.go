package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/agent/providers"
	"github.com/charmbracelet/crush/internal/agent/tools/mcp"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/pubsub"
)

// Run implements Coordinator.
func (c *coordinator) Run(ctx context.Context, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, nil, nil, sessionID, prompt, attachments...)
}

// RunAccepted implements Coordinator.
func (c *coordinator) RunAccepted(ctx context.Context, accept *AcceptedRun, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, accept, nil, sessionID, prompt, attachments...)
}

// runReport delivers a subagent report: it folds into a turn in progress, or
// starts one. It runs as a turn the agent starts on its own does, so a
// headless run that owns the chat takes it in.
func (c *coordinator) runReport(ctx context.Context, sessionID string, report message.SubAgentReport) (*fantasy.AgentResult, error) {
	return c.run(ctx, nil, &report, sessionID, report.PromptText())
}

type nonInteractiveKey struct{}

// WithNonInteractive marks a prompt to an interactive coordinator as a
// non-interactive one, as server-mode `crush run` sends it to a workspace
// an app has open. It runs as a non-interactive coordinator's prompts do:
// without interactive-only tools, after MCP servers connect, and in a run
// that ends only after its helpers, jobs and questions. The run's follow-ups
// keep the mark through its context.
func WithNonInteractive(ctx context.Context) context.Context {
	return context.WithValue(ctx, nonInteractiveKey{}, true)
}

// interactiveTurn reports whether work started with ctx is interactive:
// the coordinator is, and ctx has no [WithNonInteractive] mark.
func (c *coordinator) interactiveTurn(ctx context.Context) bool {
	return c.interactive && ctx.Value(nonInteractiveKey{}) == nil
}

// run is the shared implementation behind Run and RunAccepted. When
// accept is non-nil it is threaded onto the SessionAgentCall as
// Accepted so sessionAgent.Run can consume the accept reservation under
// dispatchMu; when nil (the in-process/local path) no accept tracking
// applies. A non-nil report makes the turn deliver a subagent's report
// instead of a typed prompt.
func (c *coordinator) run(ctx context.Context, accept *AcceptedRun, report *message.SubAgentReport, sessionID string, prompt string, attachments ...message.Attachment) (*fantasy.AgentResult, error) {
	// Anything new in the chat replaces a planned usage-limit retry; if
	// it hits the limit too, it plans its own. The saved copy goes with it,
	// so a restart doesn't continue a chat you took over.
	if chatHidden(ctx, c.sessions, sessionID) {
		return nil, ErrChatLocked
	}
	c.limitRetries.drop(sessionID)
	c.clearWait(sessionID)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.tasks == nil {
		return c.runTurn(ctx, accept, report, sessionID, prompt, attachments...)
	}
	// An app's prompt in a sub-agent's own chat goes to the sub-agent.
	if report == nil && message.SubmissionID(ctx) != "" {
		if result, ok, err := c.tasks.chatMessage(ctx, accept, sessionID, prompt, attachments); ok {
			return result, err
		}
	}
	var run *sessionRun
	owner := false
	if c.interactiveTurn(ctx) {
		// A marked prompt's run owns its chat until its follow-ups end, so a
		// turn the agent starts there on its own, such as an agent CLI's
		// reply between turns, joins it, as on a non-interactive coordinator.
		// Such a turn has no submission ID; an app's prompt always has one
		// (backend.SendMessage) and runs as its own turn. The terminal's
		// hidden prompt ("Implement the plan.") has none either, so a hidden
		// turn joins only when it is an agent CLI's own reply.
		// A subagent's report is the agent's own work coming back, so it
		// joins too.
		agentStarted := report != nil || (message.SubmissionID(ctx) == "" &&
			(!message.HiddenUserMessage(ctx) || ctx.Value(cliContinueKey{}) != nil))
		if agentStarted {
			run = c.tasks.joinSessionRun(sessionID)
		}
		if run == nil {
			return c.runTurn(ctx, accept, report, sessionID, prompt, attachments...)
		}
	} else {
		run, owner = c.tasks.beginSessionRun(ctx, sessionID)
	}
	if !owner {
		var turnCtx context.Context = sessionFollowUpContext{Context: run.ctx, values: ctx}
		if sessionID != run.sessionID {
			// Descendant sessions share cancellation and lifetime, but
			// cannot complete the parent's externally correlated request.
			turnCtx = WithRunID(turnCtx, "")
		} else if run.observe(RunIDFromContext(ctx)) {
			turnCtx = WithRunID(turnCtx, RunIDFromContext(ctx))
			MarkRunCompletePublished(ctx)
		}
		ownTurn := sessionID == run.sessionID
		if ownTurn {
			run.turnStarted()
		}
		result, err := c.runTurn(turnCtx, accept, report, sessionID, prompt, attachments...)
		if ownTurn {
			run.turnEnded()
		}
		run.release(err)
		return result, err
	}
	defer c.tasks.endSessionRun(run)
	run.turnStarted()
	result, err := c.runTurn(run.ctx, accept, report, sessionID, prompt, attachments...)
	run.turnEnded()
	run.release(err)
	complete, hasComplete, err := run.wait()
	if err != nil {
		complete.SessionID = sessionID
		hasComplete = true
	}
	if run.ctx.Err() != nil {
		c.currentAgent().Cancel(sessionID)
		err = run.ctx.Err()
		complete.SessionID = sessionID
		complete.Cancelled = true
		hasComplete = true
	}
	if hasComplete {
		complete.RunID = RunIDFromContext(ctx)
		if err != nil {
			complete.Error = err.Error()
		}
		if c.runComplete != nil {
			publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			c.runComplete.PublishMustDeliver(publishCtx, pubsub.UpdatedEvent, complete)
			for _, runID := range run.observerIDs() {
				observed := complete
				observed.RunID = runID
				c.runComplete.PublishMustDeliver(publishCtx, pubsub.UpdatedEvent, observed)
			}
			MarkRunCompletePublished(ctx)
		}
		if err == nil && run.followUps {
			if result == nil {
				result = &fantasy.AgentResult{}
			}
			result.Response.Content = fantasy.ResponseContent{fantasy.TextContent{Text: complete.Text}}
		}
	}
	return result, err
}

func (c *coordinator) runTurn(ctx context.Context, accept *AcceptedRun, report *message.SubAgentReport, sessionID string, prompt string, attachments ...message.Attachment) (result *fantasy.AgentResult, err error) {
	defer c.recoverTurn(ctx, sessionID, &err)
	if err := c.awaitTurnReady(ctx); err != nil {
		return nil, err
	}

	// refresh models before each run. Snapshot the agent first: the run,
	// its model settings, and the model refresh below must all target the
	// same agent even if SetMainAgent swaps the main agent mid-flight.
	agent, agentName := c.activeAgent()
	if !agent.IsSessionBusy(sessionID) && (accept == nil || !accept.followUp) {
		c.fallbackBeforeTurn(ctx, sessionID)
	}
	// Snapshot whether lazy MCP startup is still pending BEFORE building the
	// agent's tool list so a concurrent turn that finishes startup between
	// updateAgentModels and the CLI check below still triggers a tool refresh.
	wasLazy := mcp.NeedsLazyStart()
	if err := c.updateAgentModels(ctx, agent, agentName); err != nil {
		return nil, fmt.Errorf("failed to update models: %w", err)
	}

	// The request's settings and the request itself come from the model
	// the chat runs on (owner, 2026-10-24: every chat owns its model).
	model, err := agent.ChatModel(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if kind := c.providerKind(model.ModelCfg.Provider); kind != "" {
		blocked, blockErr, warn := c.checkAccountStopRule(ctx, kind, model.ModelCfg.Account, model.ModelCfg.Model, true)
		if warn != "" {
			c.fallbackNotice(ctx, sessionID, warn)
		}
		if blocked {
			// A fresh reading may now let the fallback order move this chat.
			if !agent.IsSessionBusy(sessionID) && (accept == nil || !accept.followUp) {
				c.fallbackBeforeTurn(ctx, sessionID)
				if err := c.updateAgentModels(ctx, agent, agentName); err != nil {
					return nil, fmt.Errorf("failed to update models: %w", err)
				}
				model, err = agent.ChatModel(ctx, sessionID)
				if err != nil {
					return nil, err
				}
				nextKind := c.providerKind(model.ModelCfg.Provider)
				blocked, blockErr, warn = c.checkAccountStopRule(ctx, nextKind, model.ModelCfg.Account, model.ModelCfg.Model, false)
				if warn != "" {
					c.fallbackNotice(ctx, sessionID, warn)
				}
			}
			if blocked {
				return nil, blockErr
			}
		}
	}
	// Built-in API models use Crush's own MCP clients; external agent CLIs
	// manage their own MCP servers and never call these clients.
	if _, isCLI := model.Model.(*cliagent.Model); !isCLI && (wasLazy || mcp.NeedsLazyStart()) {
		if err := mcp.EnsureStarted(ctx); err != nil {
			return nil, fmt.Errorf("failed to start MCP servers: %w", err)
		}
		if err := c.updateAgentModels(ctx, agent, agentName); err != nil {
			return nil, fmt.Errorf("failed to update models: %w", err)
		}
	}
	call, err := c.turnModelSettings(ctx, model)
	if err != nil {
		return nil, err
	}
	call.model = model
	// Inject session_id for OpenRouter sticky routing (no-op for other providers).
	injectOpenrouterSessionID(call.ProviderOptions, sessionID)

	// Coalesce per-attempt RunComplete payloads so only the final
	// outcome reaches subscribers. Without this, the first attempt's
	// failed RunComplete (unauthorized) would race ahead of the
	// retry's success, and `crush run` would exit on the stale error
	// before ever seeing the retry result. Each attempt's
	// SessionAgentCall.OnComplete hook overwrites latest; we publish
	// exactly once after retries resolve, via PublishMustDeliver, so
	// a momentarily-full subscriber buffer can't silently drop the
	// terminal event.
	var (
		latest    notify.RunComplete
		hasLatest bool
	)
	onComplete := func(rc notify.RunComplete) {
		latest = rc
		hasLatest = true
	}
	// Unlike the per-turn retry closure, the session owner outlives queued
	// dispatch. Its callback can safely stay on calls after enqueueing.
	sessionRun := sessionRunFromContext(ctx, sessionID)
	if sessionRun != nil {
		onComplete = sessionRun.record
	}
	// Propagate the caller-supplied RunID (set via agent.WithRunID
	// at the HTTP boundary in backend.SendMessage) onto the
	// SessionAgentCall so the terminal RunComplete event echoes it
	// back. Both attempts in the retry chain reuse the same RunID;
	// the coalesce closure publishes the final outcome under that
	// same correlator.
	runID := RunIDFromContext(ctx)
	channel := ChannelFromContext(ctx)
	c.syncSessionChannel(ctx, sessionID, channel)
	// Before the first turn on a session, tell it about any subagent a
	// previous process left without a report.
	c.reconcileDispatches(ctx, agent, sessionID)
	call.SessionID = sessionID
	call.SubmissionID = message.SubmissionID(ctx)
	call.RunID = runID
	call.Channel = channel
	call.Prompt = prompt
	call.Report = report
	call.HostContext = c.hostContext.Get()
	call.HiddenUserMessage = message.HiddenUserMessage(ctx)
	call.FallbackContinue = message.FallbackContinue(ctx)
	call.CLIContinue = ctx.Value(cliContinueKey{}) != nil
	call.CheckIn = ctx.Value(checkInKey{}) != nil
	call.Attachments = attachments
	call.OnComplete = onComplete
	call.Accepted = accept
	if accept != nil {
		call.questionMessageID = accept.questionMessageID
	}
	call.NonInteractive = !c.interactiveTurn(ctx)
	call.sessionRun = sessionRun

	beforeLoaded := c.skillTracker.LoadedNames()
	startModel := model.ModelCfg
	var originalErr error
	for moves := 0; ; moves++ {
		result, originalErr = agent.Run(ctx, call)
		if originalErr == nil || c.interactiveTurn(ctx) || ctx.Err() != nil || moves >= nonInteractiveFallbackMoves {
			break
		}
		if !c.nonInteractiveFallback(ctx, sessionID, startModel, model.ModelCfg, originalErr) {
			break
		}
		fallbackLazy := mcp.NeedsLazyStart()
		if err := c.updateAgentModels(ctx, agent, agentName); err != nil {
			originalErr = fmt.Errorf("failed to update models: %w", err)
			break
		}
		nextModel, err := agent.ChatModel(ctx, sessionID)
		if err != nil {
			originalErr = err
			break
		}
		if _, isCLI := nextModel.Model.(*cliagent.Model); !isCLI && (fallbackLazy || mcp.NeedsLazyStart()) {
			if err := mcp.EnsureStarted(ctx); err != nil {
				originalErr = fmt.Errorf("failed to start MCP servers: %w", err)
				break
			}
			if err := c.updateAgentModels(ctx, agent, agentName); err != nil {
				originalErr = fmt.Errorf("failed to update models: %w", err)
				break
			}
		}
		nextCall, err := c.turnModelSettings(ctx, nextModel)
		if err != nil {
			originalErr = err
			break
		}
		model = nextModel
		nextCall.model = model
		injectOpenrouterSessionID(nextCall.ProviderOptions, sessionID)
		nextCall.SessionID = sessionID
		nextCall.SubmissionID = message.SubmissionID(ctx)
		nextCall.RunID = runID
		nextCall.Channel = channel
		nextCall.Prompt = limitRetryPrompt
		nextCall.FallbackContinue = true
		nextCall.HostContext = c.hostContext.Get()
		nextCall.OnComplete = onComplete
		nextCall.NonInteractive = true
		nextCall.sessionRun = sessionRun
		call = nextCall
	}
	logTurnSkillUsage(sessionID, prompt, c.activeSkills, c.skillTracker, beforeLoaded)
	c.handleAccountError(ctx, sessionID, model.ModelCfg, originalErr)

	// Ask only if still unauthorized after retry — a successful retry
	// means the user doesn't need to re-authenticate. AWS SSO is handled
	// transparently inside OnAuthRefresh, so it needs no post-run notice.
	c.askToSignInAgain(originalErr, model)

	if hasLatest && c.runComplete != nil && sessionRunFromContext(ctx, sessionID) == nil {
		c.runComplete.PublishMustDeliver(ctx, pubsub.UpdatedEvent, latest)
		// Signal to the dispatcher (backend.runAgent) that the
		// authoritative terminal RunComplete for this run was already
		// emitted, so it does not publish a duplicate fallback for the
		// error it is about to receive.
		MarkRunCompletePublished(ctx)
	}
	return result, originalErr
}

// awaitTurnReady waits for the coordinator to finish starting and, for
// non-interactive runs, for MCP servers to connect.
func (c *coordinator) awaitTurnReady(ctx context.Context) error {
	if err := c.readyWg.Wait(); err != nil {
		return err
	}

	// MCP servers connect asynchronously (see mcp.Initialize).
	//
	// Interactive runs never wait for that to finish: the tool list below
	// is built from whatever is registered right now, servers still
	// connecting are simply absent from this run's palette, and they are
	// picked up by later runs once they register and publish
	// EventToolsListChanged. Blocking here froze the TUI for the duration
	// of the slowest server's connect timeout whenever a prompt was sent
	// before initialization finished — most visibly on the first message.
	//
	// Non-interactive runs get a single shot at the tool palette, so they
	// do wait for initialization to settle — but bounded by InitWaitBudget
	// rather than each server's connect timeout, so a server wedged
	// mid-handshake cannot stall a headless run for minutes. Past the
	// budget the turn proceeds without the stragglers; their tools simply
	// stay absent from this run.
	if !c.interactiveTurn(ctx) {
		if err := mcp.WaitForInitBudget(ctx, mcp.InitWaitBudget); err != nil {
			return fmt.Errorf("failed to wait for MCP initialization: %w", err)
		}
	}
	return nil
}

// turnModelSettings returns a call carrying the model's output limit,
// sampling options and auth refresh, refreshing an expired OAuth token
// first.
func (c *coordinator) turnModelSettings(ctx context.Context, model Model) (SessionAgentCall, error) {
	maxTokens := model.CatwalkCfg.DefaultMaxTokens
	if model.ModelCfg.MaxTokens != 0 {
		maxTokens = model.ModelCfg.MaxTokens
	}

	providerCfg, ok := c.cfg.Config().Providers.Get(model.ModelCfg.Provider)
	if !ok {
		return SessionAgentCall{}, errModelProviderNotConfigured
	}

	mergedOptions, temp, topP, topK, freqPenalty, presPenalty := mergeCallOptions(model, providerCfg)

	if err := c.refreshTokenIfExpired(ctx, providerCfg); err != nil {
		// NOTE(@andreynering): We don't return here because the event handling to ask the user to reauthenticate
		// depends on the flow below. If refresh fails, proceed with the token we have.
		slog.Error("Failed to refresh OAuth2 token. Proceeding with existing token.", "error", err)
	}

	return SessionAgentCall{
		MaxOutputTokens:  maxTokens,
		ProviderOptions:  mergedOptions,
		Temperature:      temp,
		TopP:             topP,
		TopK:             providers.CallTopK(providerCfg, topK),
		FrequencyPenalty: freqPenalty,
		PresencePenalty:  presPenalty,
		OnAuthRefresh:    c.makeAuthRefreshCallback(providerCfg),
	}, nil
}

// syncSessionChannel reconciles the session's persisted channel binding with
// the origin of the turn about to run. A channel-originated turn (re)binds
// the session to that channel — the newest push wins — and a local turn
// clears a stale binding, since the session is no longer channel-driven once
// the user takes it over directly. This is the binding's whole lifecycle:
// it is only ever a reflection of the most recent turn's origin, and the
// column is dropped with the session row when the session is deleted, so
// there is no separate state to reap.
//
// Failures are logged and the turn proceeds: the binding is provenance for
// reply routing, not a precondition for running.
func (c *coordinator) syncSessionChannel(ctx context.Context, sessionID, channel string) {
	sess, err := c.sessions.Get(ctx, sessionID)
	if err != nil {
		// A missing session is expected (it may be created later in the
		// run), but a real database failure would otherwise be silent.
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("Failed to load session for channel binding sync",
				"session", sessionID, "channel", channel, "error", err)
		}
		return
	}
	if sess.Channel == channel {
		return
	}
	if _, err := c.sessions.SetChannel(ctx, sessionID, channel); err != nil {
		slog.Warn("Failed to sync session channel binding",
			"session", sessionID, "channel", channel, "error", err)
	}
}
