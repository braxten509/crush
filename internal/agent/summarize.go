package agent

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"

	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/hooks"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
)

//go:embed templates/summary.md
var summaryPrompt []byte

// Summarize compacts the session on the user's request. It returns
// ErrCompactionBlocked when a PreCompact hook blocks it.
func (a *sessionAgent) Summarize(ctx context.Context, sessionID string, opts fantasy.ProviderOptions, onAuthRefresh func(context.Context, *fantasy.ProviderError) error) error {
	return a.summarize(ctx, sessionID, compactTriggerManual, opts, onAuthRefresh)
}

// summarize compacts the session; trigger tells the PreCompact and
// PostCompact hooks whether the user asked for it or the turn ran long.
func (a *sessionAgent) summarize(ctx context.Context, sessionID, trigger string, opts fantasy.ProviderOptions, onAuthRefresh func(context.Context, *fantasy.ProviderError) error) error {
	if a.IsSessionBusy(sessionID) {
		return ErrSessionBusy
	}
	// A summary replaces the agent's memory: resend kept skills in full.
	defer forgetKeptSkillsSent(sessionID)

	// A chat is compacted on its own model (owner, 2026-10-24), or on the
	// compaction model set in Settings (owner, 2026-10-25).
	chatModel, buildErr := a.ChatModel(ctx, sessionID)
	if buildErr != nil && a.cfg != nil && a.cfg.Config().UsesTrustedRouter(chatModel.ModelCfg.Provider) {
		return buildErr
	}
	if m, modelOpts, ok := a.compactionModel(chatModel); ok {
		chatModel, opts, onAuthRefresh = m, modelOpts, nil
	}
	systemPromptPrefix := a.promptPrefixFor(chatModel)

	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}
	full, err := a.activeHistory(ctx, sessionID)
	if err != nil {
		return err
	}
	msgs := sinceSummary(full, currentSession.SummaryMessageID)
	if len(msgs) == 0 {
		// Nothing to summarize.
		return nil
	}

	if pre := a.hooks.Run(ctx, hooks.Event{Name: hooks.EventPreCompact, SessionID: sessionID, Trigger: trigger}); pre.Blocked() {
		return fmt.Errorf("%w: %s", ErrCompactionBlocked, pre.Reason)
	}

	aiMsgs, _ := a.preparePrompt(msgs, chatModel.CatwalkCfg.Capabilities.Vision, chatModel.CatwalkCfg.Capabilities.Audio)
	aiMsgs = a.trimPreparedPrompt(sessionID, full, aiMsgs, chatModel, approxTokenCount(string(summaryPrompt))+approxTokenCount(systemPromptPrefix))

	genCtx, cancel := context.WithCancel(ctx)
	// Inside a turn (automatic compaction) Stop still names that turn; a
	// manual summary runs outside any turn and names none.
	ac := &activeCancel{cancel: cancel, turnID: message.TurnIDFrom(ctx)}
	a.activeRequests.Set(sessionID, ac)
	defer a.activeRequests.CompareAndDelete(sessionID, ac)
	defer cancel()
	defer func() {
		if flushErr := a.messages.FlushAll(ctx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after summarize", "error", flushErr)
		}
	}()

	agent := fantasy.NewAgent(
		chatModel.Model,
		fantasy.WithSystemPrompt(string(summaryPrompt)),
		fantasy.WithUserAgent(userAgent),
	)
	summaryMessage, err := a.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:             message.Assistant,
		Model:            chatModel.ModelCfg.Model,
		Provider:         chatModel.ModelCfg.Provider,
		IsSummaryMessage: true,
	})
	if err != nil {
		return err
	}

	summaryPromptText := buildSummaryPrompt(currentSession.Todos)

	var resp *fantasy.AgentResult
	if cliModel, ok := chatModel.Model.(*cliagent.Model); ok {
		resp, err = a.cliSummarize(genCtx, cliModel, sessionID, chatModel.ModelCfg.ReasoningEffort, full, summaryPromptText, &summaryMessage)
	}
	if resp == nil && err == nil {
		resp, err = agent.Stream(genCtx, a.summaryStreamCall(genCtx, sessionID, chatModel, summaryPromptText, aiMsgs, opts, onAuthRefresh, systemPromptPrefix, &summaryMessage))
	}
	if err != nil {
		return a.failSummary(ctx, &summaryMessage, err)
	}

	for _, step := range resp.Steps {
		summaryMessage.PrismModelID, summaryMessage.PrismModelName = extractPrismModel(step.ProviderMetadata)
		summaryMessage.PrismHypercreditSavings, summaryMessage.PrismDollarSavings = extractPrismSavings(step.ProviderMetadata)
	}
	// A compaction summary that stopped short is the record the session
	// goes on reading from, so record and log why it is incomplete
	// rather than filing it under a clean end_turn. Unknown finishes
	// (providers that never report one) keep the historical end_turn.
	finishReason, finishMessage, finishDetails := turnFinish(chatModel, sessionID, resp.Response.FinishReason)
	if finishReason == message.FinishReasonUnknown {
		finishReason = message.FinishReasonEndTurn
	}
	summaryMessage.AddFinish(finishReason, finishMessage, finishDetails)
	err = a.messages.Update(genCtx, summaryMessage)
	if err != nil {
		return err
	}

	if err := a.saveSummaryUsage(genCtx, chatModel, currentSession, resp, summaryMessage); err != nil {
		return err
	}
	a.hooks.Run(ctx, hooks.Event{Name: hooks.EventPostCompact, SessionID: sessionID, Trigger: trigger})
	return a.runQueuedAfterSummary(ctx, sessionID, cancel)
}

// summaryStreamCall streams the summary into summaryMessage as it arrives.
func (a *sessionAgent) summaryStreamCall(genCtx context.Context, sessionID string, model Model, summaryPromptText string, aiMsgs []fantasy.Message, opts fantasy.ProviderOptions, onAuthRefresh func(context.Context, *fantasy.ProviderError) error, systemPromptPrefix string, summaryMessage *message.Message) fantasy.AgentStreamCall {
	return fantasy.AgentStreamCall{
		Prompt:          summaryPromptText,
		Messages:        aiMsgs,
		Headers:         sessionHeaders(sessionID),
		ProviderOptions: opts,
		OnAuthRefresh:   onAuthRefresh,
		ModelProvider: func() fantasy.LanguageModel {
			return a.currentBuildOf(model)
		},
		PrepareStep: func(callContext context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = sanitizeStepMessages(options.Messages)
			prepared.Messages = a.workaroundProviderMediaLimitations(prepared.Messages, model)
			if systemPromptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{fantasy.NewSystemMessage(systemPromptPrefix)}, prepared.Messages...)
			}
			return callContext, prepared, nil
		},
		OnReasoningDelta: func(id string, text string) error {
			summaryMessage.AppendReasoningContent(text)
			return a.messages.Update(genCtx, *summaryMessage)
		},
		OnReasoningEnd: func(id string, reasoning fantasy.ReasoningContent) error {
			// Handle anthropic signature.
			if anthropicData, ok := reasoning.ProviderMetadata["anthropic"]; ok {
				if signature, ok := anthropicData.(*anthropic.ReasoningOptionMetadata); ok && signature.Signature != "" {
					summaryMessage.AppendReasoningSignature(signature.Signature)
				}
			}
			summaryMessage.FinishThinking()
			return a.messages.Update(genCtx, *summaryMessage)
		},
		OnTextDelta: func(id, text string) error {
			summaryMessage.AppendContent(text)
			return a.messages.Update(genCtx, *summaryMessage)
		},
	}
}

// failSummary ends a summary that failed. A cancelled summary is removed;
// any other failure is recorded on the summary message so the UI stops
// spinning.
func (a *sessionAgent) failSummary(ctx context.Context, summaryMessage *message.Message, err error) error {
	isCancelErr := errors.Is(err, context.Canceled)
	if isCancelErr {
		// User cancelled summarize we need to remove the summary message.
		deleteErr := a.messages.Delete(ctx, summaryMessage.ID)
		return deleteErr
	}
	// Mark the summary message as finished with an error so the UI
	// stops spinning.
	summaryMessage.AddFinish(message.FinishReasonError, "Summarization Error", err.Error())
	if updateErr := a.messages.Update(ctx, *summaryMessage); updateErr != nil {
		return updateErr
	}
	return err
}

// saveSummaryUsage records the summary's cost and makes it the session's
// summary message, resetting the context token counts.
func (a *sessionAgent) saveSummaryUsage(ctx context.Context, chatModel Model, currentSession session.Session, resp *fantasy.AgentResult, summaryMessage message.Message) error {
	overrideCost := a.stepsOpenrouterCost(resp.Steps)
	if hyperCost := a.hyperStepsCost(chatModel, resp.Steps); hyperCost != nil {
		overrideCost = hyperCost
	}
	// Just in case, get just the last usage info.
	usage := resp.Response.Usage
	_, err := a.sessions.Edit(ctx, currentSession.ID, func(current *session.Session) bool {
		a.updateSessionUsage(chatModel, current, resp.TotalUsage, overrideCost, false)
		current.SummaryMessageID = summaryMessage.ID
		current.CompletionTokens = summaryCompletionTokens(usage, summaryMessage)
		current.PromptTokens = 0
		current.EstimatedUsage = usageIsZero(usage)
		return true
	})
	return err
}

// runQueuedAfterSummary releases the summary's active request and runs the
// prompts queued while it was summarizing.
func (a *sessionAgent) runQueuedAfterSummary(ctx context.Context, sessionID string, cancel context.CancelFunc) error {
	// Release the active request before processing queued messages so that
	// Run() does not see the session as busy.
	mu := a.sessionMu(sessionID)
	mu.Lock()
	a.activeRequests.Del(sessionID)
	cancel()

	// Process any messages that were queued while summarizing.
	queuedMessages, ok := a.messageQueue.Get(sessionID)
	if !ok || len(queuedMessages) == 0 {
		mu.Unlock()
		return nil
	}
	calls, canceled := a.drainQueueForStepLocked(sessionID)
	if len(calls) == 0 {
		mu.Unlock()
		a.publishCanceledQueueDrops(canceled)
		return nil
	}
	next := a.reserveBatchLocked(calls)
	mu.Unlock()
	a.publishCanceledQueueDrops(canceled)
	_, qErr := a.Run(ctx, next)
	return qErr
}

// buildSummaryPrompt constructs the prompt text for session summarization.
func buildSummaryPrompt(todos []session.Todo) string {
	var sb strings.Builder
	sb.WriteString("Provide a detailed summary of our conversation above.")
	if len(todos) > 0 {
		sb.WriteString("\n\n## Current Todo List\n\n")
		for _, t := range todos {
			fmt.Fprintf(&sb, "- [%s] %s\n", t.Status, t.Content)
		}
		sb.WriteString("\nInclude these tasks and their statuses in your summary. ")
		sb.WriteString("Instruct the resuming assistant to use the `todos` tool to continue tracking progress on these tasks.")
	}
	return sb.String()
}

func summaryCompletionTokens(usage fantasy.Usage, summaryMessage message.Message) int64 {
	if usage.OutputTokens != 0 {
		return usage.OutputTokens
	}
	return approxTokenCount(summaryMessage.Content().Text) + approxTokenCount(summaryMessage.ReasoningContent().String())
}

// compactionChoice is the model set in Settings to compact a chat on chat,
// when it can: an agent CLI chat keeps its own memory, an agent CLI can't
// compact another chat, and a missing or disabled provider (or the chat's
// own model) means the chat compacts on its own model.
func compactionChoice(cfg *config.Config, chat config.SelectedModel, chatIsCLI bool) (config.SelectedModel, bool) {
	if cfg == nil || chatIsCLI || cfg.UsesTrustedRouter(chat.Provider) {
		return config.SelectedModel{}, false
	}
	choice, ok := cfg.Models[config.SelectedModelTypeCompact]
	if !ok || choice.Provider == "" || choice.Model == "" || choice.Provider == chat.Provider && choice.Model == chat.Model {
		return config.SelectedModel{}, false
	}
	provider, ok := cfg.Providers.Get(choice.Provider)
	if !ok || provider.Disable || config.IsCLIProviderType(provider.Type) {
		return config.SelectedModel{}, false
	}
	return choice, true
}

// compactionModel builds the compaction model for a chat on chatModel, with
// its own call options. ok is false when the chat compacts on its own model,
// including when the set model can't be built.
func (a *sessionAgent) compactionModel(chatModel Model) (Model, fantasy.ProviderOptions, bool) {
	if a.cfg == nil {
		return Model{}, nil, false
	}
	_, chatIsCLI := chatModel.Model.(*cliagent.Model)
	choice, ok := compactionChoice(a.cfg.Config(), chatModel.ModelCfg, chatIsCLI)
	if !ok {
		return Model{}, nil, false
	}
	data, err := json.Marshal(choice)
	if err != nil {
		return Model{}, nil, false
	}
	built, ok := a.modelForChat(data)
	if !ok {
		return Model{}, nil, false
	}
	provider, _ := a.cfg.Config().Providers.Get(choice.Provider)
	return built, getProviderOptions(built, provider), true
}
