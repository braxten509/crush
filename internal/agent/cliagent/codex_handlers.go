package cliagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"charm.land/fantasy"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/agent/tools/shelltool"
	"github.com/charmbracelet/crush/internal/config"
)

// handleResponse handles Codex's response to one of Crush's requests. An
// error ends the turn.
func (r *codexRun) handleResponse(id string, msg rpcMessage) error {
	switch {
	case id == "crush-context-config":
		if msg.Error == nil {
			var res struct {
				Config codexContextSettings `json:"config"`
			}
			if json.Unmarshal(msg.Result, &res) == nil {
				r.contextSettings = res.Config
			}
		}
		return r.reportContext()
	case id == "ctrl-b-list":
		return r.continueAfterCtrlB(msg)
	case id == codexHooksID || id == codexTrustID:
		// A Codex without hooks still runs; Crush's own checks remain.
		if msg.Error != nil {
			slog.Warn("Codex did not take Crush's secrets guard", "error", msg.Error.Message)
		}
		if trust := codexGuardTrust(msg.Result); id == codexHooksID && msg.Error == nil && trust != nil {
			_ = r.p.send(trust)
		} else {
			r.startThread()
		}
		return nil
	case id == "stall":
		// Most likely the turn ended before the interrupt reached it; if
		// not, the wait starts over.
		if msg.Error != nil {
			r.retrying = false
			if r.stall != nil {
				r.stall.Reset(r.stallWait())
			}
		}
		return nil
	case strings.HasPrefix(id, "steer-"):
		// A steer that missed the turn is never confirmed, so it
		// runs as the next turn instead.
		if msg.Error != nil {
			slog.Debug("Codex did not take a steered message", "error", msg.Error.Message)
		}
		return nil
	}
	if msg.Error != nil {
		if id == codexThreadID && r.t.Resume != "" {
			return ErrResume
		}
		return fmt.Errorf("Codex: %s", msg.Error.Message)
	}
	switch id {
	case codexInitID:
		_ = r.p.send(map[string]any{"method": "initialized"})
		_ = r.p.send(map[string]any{"id": codexHooksID, "method": "hooks/list", "params": map[string]any{"cwds": []string{r.m.Dir}}})
	case codexThreadID:
		var res struct {
			Model       string  `json:"model"`
			ServiceTier *string `json:"serviceTier"`
			Thread      struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		_ = json.Unmarshal(msg.Result, &res)
		if res.Model != "" {
			r.credits.selectedModel = res.Model
		}
		if r.m.ServiceTier == "" && res.ServiceTier != nil {
			r.credits.tier = *res.ServiceTier
		}
		r.threadID = res.Thread.ID
		if err := r.t.Emit(Event{Type: EventSession, Session: r.threadID}); err != nil {
			return err
		}
		r.startTurn(codexInput(withSavedImagePaths(r.t.Prompt, r.t.Attachments), r.t.Attachments))
	case codexTurnID:
		var res struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		_ = json.Unmarshal(msg.Result, &res)
		r.active.Store(&[2]string{r.threadID, res.Turn.ID})
	}
	return nil
}

// continueAfterCtrlB starts the turn that tells the model which terminal
// sessions its backgrounded commands run in.
func (r *codexRun) continueAfterCtrlB(msg rpcMessage) error {
	var res struct {
		Data []struct {
			ItemID    string `json:"itemId"`
			OSPID     int    `json:"osPid"`
			Command   string `json:"command"`
			ProcessID string `json:"processId"`
		} `json:"data"`
	}
	if msg.Error == nil {
		_ = json.Unmarshal(msg.Result, &res)
	}
	var sessions []string
	for _, d := range res.Data {
		if _, pending := r.openCmds[d.ItemID]; !pending || d.ProcessID == "" {
			continue
		}
		r.trackTerminal(d.ItemID, d.Command, d.OSPID)
		r.backgrounded[d.ItemID] = true
		sessions = append(sessions, d.ProcessID)
	}
	var unconfirmed []string
	for id := range r.openCmds {
		out := "No running background terminal was confirmed. The command may have finished or stopped; check its result before retrying."
		if r.backgrounded[id] {
			out = "Moved to the background. Still running."
		} else {
			unconfirmed = append(unconfirmed, id+": "+r.calls[id][1])
		}
		if err := r.emitResult(id, out, !r.backgrounded[id]); err != nil {
			return err
		}
		// A late completion still reaches Codex itself. Crush has already
		// answered this call, so it must not append a second result for it.
		delete(r.calls, id)
		delete(r.openItems, id)
	}
	clear(r.openCmds)
	r.running.Store(0)
	note := codexCtrlB(sessions)
	if len(sessions) > 0 && r.t.CodexBackground != nil && !r.m.Guarded {
		note += " Crush will report the result to this chat when the command ends."
	}
	if len(unconfirmed) > 0 {
		note += "\nThese commands have no confirmed running terminal; check their results and changed files before retrying any of them:\n" + strings.Join(unconfirmed, "\n")
	}
	r.startTurn([]any{map[string]any{"type": "text", "text": note, "text_elements": []any{}}})
	return nil
}

// handleNotification handles a notification from Codex. done reports that
// the turn ended, with err.
func (r *codexRun) handleNotification(msg rpcMessage) (done bool, err error) {
	var params codexParams
	if (strings.HasPrefix(msg.Method, "item/") || msg.Method == "thread/tokenUsage/updated") && time.Since(r.lastActivity) >= time.Second {
		if err := r.t.Emit(Event{Type: EventActivity}); err != nil {
			return true, err
		}
		r.lastActivity = time.Now()
	}
	_ = json.Unmarshal(msg.Params, &params)
	switch msg.Method {
	case "error":
		return r.handleErrorNotification(msg.Params)
	case "item/agentMessage/delta":
		r.sawModelOutput = true
		r.writing = false
		r.writingDeferred = false
		if r.compacting {
			break
		}
		r.textOpen = true
		err = r.t.Emit(Event{Type: EventText, Text: params.Delta})
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		r.sawModelOutput = true
		r.writing = false
		r.writingDeferred = false
		if r.compacting {
			break
		}
		r.reasoned = true
		err = r.t.Emit(Event{Type: EventReasoning, Text: params.Delta})
	case "item/reasoning/summaryPartAdded":
		// Each part is its own heading; without a break between them the
		// thought line would show every heading run together.
		if r.reasoned && !r.compacting {
			err = r.t.Emit(Event{Type: EventReasoning, Text: "\n\n"})
		}
	case "item/commandExecution/outputDelta":
		if r.output[params.ItemID] == nil {
			r.output[params.ItemID] = &strings.Builder{}
		}
		r.output[params.ItemID].WriteString(params.Delta)
	case "thread/tokenUsage/updated":
		r.recordCreditUsage(params)
		err = r.handleTokenUsage(params)
	case "model/rerouted":
		var route struct {
			ToModel string `json:"toModel"`
		}
		if ids := r.active.Load(); ids != nil && ids[0] == params.ThreadID && ids[1] == params.TurnID {
			if json.Unmarshal(msg.Params, &route) == nil && route.ToModel != "" {
				r.credits.start(params.TurnID)
				r.credits.model = route.ToModel
			}
		}
	case "account/rateLimits/updated":
		var up struct {
			RateLimits codexSnapshot `json:"rateLimits"`
		}
		if json.Unmarshal(msg.Params, &up) == nil && (up.RateLimits.LimitID == nil || *up.RateLimits.LimitID == "codex") {
			storeLimitsReading(limitKey{config.TypeCodexCLI, r.m.Account}, sharedLimits{
				Limits: up.RateLimits.limits(), Refills: -1, Credits: up.RateLimits.Credits, ReadAt: time.Now(),
			})
		}
	case "turn/plan/updated":
		r.sawModelOutput = true
		var up struct {
			Plan any `json:"plan"`
		}
		_ = json.Unmarshal(msg.Params, &up)
		if input, ok := todoInput(up.Plan); ok {
			err = r.t.Emit(Event{Type: EventTodos, Input: input})
		}
	case "turn/completed":
		return r.handleTurnCompleted(params)
	case "thread/compacted":
		r.compacting = false
		err = r.t.Emit(Event{Type: EventCompacting})
	case "item/started":
		if params.Item.Type != "userMessage" {
			r.sawModelOutput = true
		}
		r.writing = false
		r.writingDeferred = false
		r.openItems[params.Item.ID] = params.Item.Type
		err = r.handleItemStarted(params.Item)
	case "item/completed":
		delete(r.openItems, params.Item.ID)
		err = r.handleItemCompleted(params.Item)
	}
	return err != nil, err
}

// handleErrorNotification handles Codex app-server "error" notifications.
// Terminal errors and capacity/usage-limit errors end the turn right away so
// Crush shows the message (and can fall back) instead of waiting silently.
func (r *codexRun) handleErrorNotification(raw json.RawMessage) (bool, error) {
	var notice struct {
		Error struct {
			Message           string          `json:"message"`
			AdditionalDetails string          `json:"additionalDetails"`
			CodexErrorInfo    json.RawMessage `json:"codexErrorInfo"`
		} `json:"error"`
		WillRetry bool   `json:"willRetry"`
		TurnID    string `json:"turnId"`
	}
	if json.Unmarshal(raw, &notice) != nil {
		return false, nil
	}
	if notice.TurnID != "" {
		if active := r.active.Load(); active != nil && active[1] != "" && active[1] != notice.TurnID {
			return false, nil
		}
	}
	detail := codexErrorDetail(notice.Error.Message, notice.Error.AdditionalDetails, string(notice.Error.CodexErrorInfo))
	if !notice.WillRetry {
		if detail == "" {
			detail = "turn failed"
		}
		return true, errors.New("Codex: " + detail)
	}
	if codexFailFastError(detail, string(notice.Error.CodexErrorInfo)) {
		r.cancel()
		if detail == "" {
			detail = "Selected model is at capacity. Please try a different model."
		}
		return true, errors.New("Codex: " + detail)
	}
	return false, nil
}

func codexErrorDetail(message, additional, info string) string {
	message = strings.TrimSpace(message)
	additional = strings.TrimSpace(additional)
	switch {
	case additional != "" && (message == "" || strings.HasPrefix(strings.ToLower(message), "reconnecting")):
		return additional
	case message != "" && additional != "" && !strings.Contains(message, additional):
		if MatchesCapacityText(additional) || MatchesUsageLimitText(additional) {
			return additional
		}
		return message + ": " + additional
	case message != "":
		return message
	case additional != "":
		return additional
	default:
		return strings.Trim(strings.TrimSpace(info), `"`)
	}
}

func codexFailFastError(detail, info string) bool {
	if MatchesCapacityText(detail) || MatchesCapacityText(info) || MatchesUsageLimitText(detail) || MatchesUsageLimitText(info) {
		return true
	}
	lower := strings.ToLower(detail + " " + info)
	return strings.Contains(lower, "too many requests") || strings.Contains(lower, "429") || strings.Contains(lower, "usagelimitexceeded")
}

func (r *codexRun) handleTokenUsage(params codexParams) error {
	u := params.TokenUsage
	if u == nil {
		return nil
	}
	if u.ModelContextWindow > 0 {
		r.reportedWindow = u.ModelContextWindow
		if !r.t.NoTools && !r.contextRequested {
			r.contextRequested = true
			_ = r.p.send(map[string]any{"id": "crush-context-config", "method": "config/read", "params": map[string]any{"cwd": r.m.Dir, "includeLayers": false}})
		}
	}
	if err := r.reportContext(); err != nil {
		return err
	}
	return r.t.Emit(Event{Type: EventUsage, Usage: fantasy.Usage{
		InputTokens:     u.Last.InputTokens - u.Last.CachedInputTokens,
		OutputTokens:    u.Last.OutputTokens,
		ReasoningTokens: u.Last.ReasoningTokens,
		TotalTokens:     u.Last.TotalTokens,
		CacheReadTokens: u.Last.CachedInputTokens,
	}})
}

// handleTurnCompleted ends the turn, unless Ctrl+B interrupted it to move
// commands to the background: then a follow-up turn starts once their
// terminal sessions are known.
func (r *codexRun) handleTurnCompleted(params codexParams) (done bool, err error) {
	if err := r.emitTurnMarker(params.Turn.ID); err != nil {
		return true, err
	}
	if params.Turn.Status == "interrupted" && r.movedToBg.Load() && r.ctx.Err() == nil {
		r.movedToBg.Store(false)
		r.retrying = false // Ctrl+B goes first; its turn goes on
		r.active.Store(nil)
		// The interrupt alone does not prove the commands survived. Their
		// results and the follow-up wait until Codex confirms its terminals.
		_ = r.p.send(map[string]any{"id": "ctrl-b-list", "method": "thread/backgroundTerminals/list", "params": map[string]any{"threadId": r.threadID}})
		return false, nil
	}
	if params.Turn.Status == "interrupted" && r.retrying && r.ctx.Err() == nil {
		// Stopped by [codexRun.retryStalled]: ask again in a new turn.
		r.retrying = false
		r.stallRetries++
		r.active.Store(nil)
		r.startTurn([]any{map[string]any{"type": "text", "text": codexStallNote, "text_elements": []any{}}})
		return false, nil
	}
	r.retrying = false
	switch params.Turn.Status {
	case "completed":
		r.finished = true
		return true, nil
	case "interrupted":
		return true, context.Canceled
	}
	if e := params.Turn.Error; e != nil {
		return true, errors.New("Codex: " + e.Message)
	}
	return true, errors.New("Codex: turn " + params.Turn.Status)
}

// emitTurnMarker reports the Codex turn that just completed as Codex's own
// ID for the reply so far: one marker per turn.
func (r *codexRun) emitTurnMarker(turnID string) error {
	if turnID == "" || r.threadID == "" || !r.t.marks() {
		return nil
	}
	return r.t.Emit(Event{Type: EventMarker, Marker: &Marker{Native: r.threadID, ID: turnID, Kind: MarkerTurn, For: MarkerForAssistant}})
}

func (r *codexRun) handleItemStarted(item codexItem) (err error) {
	// A command Codex handed back still running (its yield time ran
	// out) goes on as a background terminal once the model moves on.
	// Its item stays open until it exits.
	if item.Type != "userMessage" {
		for id, started := range r.openCmds {
			if time.Since(started) <= shelltool.ForegroundWaitLimit {
				continue
			}
			delete(r.openCmds, id)
			r.running.Add(-1)
			r.trackTerminal(id, "", 0)
			r.backgrounded[id] = true
			out := ""
			if b := r.output[id]; b != nil {
				out = strings.TrimRight(b.String(), "\n") + "\n\n"
			}
			if err := r.emitResult(id, strings.TrimLeft(out, "\n")+"Still running in the background.", false); err != nil {
				return err
			}
		}
	}
	switch item.Type {
	case "reasoning":
		if r.compacting {
			break
		}
		// Some models expose reasoning lifecycle without text deltas.
		// Preserve the activity state without manufacturing or displaying thoughts.
		err = r.t.Emit(Event{Type: EventReasoning})
	case "contextCompaction":
		r.compacting = true
		err = r.t.Emit(Event{Type: EventCompacting, Compacting: true})
	case "userMessage":
		var text strings.Builder
		for _, c := range item.Content {
			text.WriteString(c.Text)
		}
		if typed := withoutImagePaths(text.String()); r.sent.take(typed) {
			// A message steered in while the model wrote or thought cuts
			// that item short: Codex never completes it, and the reply to
			// the message starts a new step.
			for id, kind := range r.openItems {
				if kind == "agentMessage" || kind == "reasoning" {
					delete(r.openItems, id)
				}
			}
			r.textOpen, r.reasoned = false, false
			err = r.t.Emit(Event{Type: EventUserMessage, Text: typed})
		}
	case "agentMessage":
		if r.compacting {
			break
		}
		// Consecutive messages without tools in between would run
		// together.
		if r.textOpen {
			err = r.t.Emit(Event{Type: EventText, Text: "\n\n"})
		}
	case "commandExecution":
		r.openCmds[item.ID] = time.Now()
		r.running.Add(1)
		err = r.emitCall(item.ID, tools.BashToolName, marshal(map[string]string{"command": unwrapShell(item.Command), "description": ""}))
		if r.ctrlB.Load() {
			r.interruptForBg()
		}
	case "fileChange":
		r.changes[item.ID] = item.Changes
		for i, c := range item.Changes {
			name, input := codexChangeTool(c)
			if err = r.emitCall(item.ID+"#"+strconv.Itoa(i), name, input); err != nil {
				break
			}
		}
	case "imageView":
		err = r.emitCall(item.ID, tools.ViewToolName, marshal(map[string]string{"file_path": item.Path}))
	case "mcpToolCall":
		err = r.emitCall(item.ID, "mcp_"+item.Server+"_"+item.Tool, string(item.Arguments))
	case "webSearch":
		err = r.emitCall(item.ID, tools.WebSearchToolName, marshal(map[string]string{"query": item.Query}))
	}
	return err
}

func (r *codexRun) handleItemCompleted(item codexItem) (err error) {
	failed := item.Status == "failed" || item.Status == "declined"
	switch item.Type {
	case "reasoning":
		if !r.compacting {
			r.cue = cueQuiet
		}
	case "agentMessage":
		if !r.compacting && item.Phase == "commentary" {
			r.cue = cueNow
		}
	case "contextCompaction":
		r.compacting = false
		err = r.t.Emit(Event{Type: EventCompacting})
	case "commandExecution":
		if _, ok := r.calls[item.ID]; !ok || r.backgrounded[item.ID] {
			break // backgrounded here or in an earlier turn; the model reads its output itself
		}
		if _, ok := r.openCmds[item.ID]; ok {
			delete(r.openCmds, item.ID)
			r.running.Add(-1)
		}
		out := ""
		if item.AggregatedOutput != nil {
			out = *item.AggregatedOutput
		} else if b := r.output[item.ID]; b != nil {
			out = b.String()
		}
		if item.ExitCode != nil && *item.ExitCode != 0 {
			out = strings.TrimRight(out, "\n") + fmt.Sprintf("\n\nExit code %d", *item.ExitCode)
		}
		if item.Status == "declined" {
			out = "The user denied this command."
		}
		err = r.emitResult(item.ID, strings.TrimLeft(out, "\n"), failed)
	case "fileChange":
		out := "Applied"
		if failed {
			out = "Patch " + item.Status
		}
		for i, c := range r.changes[item.ID] {
			callID := item.ID + "#" + strconv.Itoa(i)
			if failed {
				err = r.emitResult(callID, out, true)
			} else {
				// Codex has usually written the file before Crush reads
				// its "before" copy, so rebuild it from the patch.
				err = r.t.Emit(Event{Type: EventToolResult, ID: callID, Name: r.calls[callID][0], Output: out, Metadata: codexChangeMetadata(r.m.Dir, c)})
			}
			if err != nil {
				break
			}
		}
	case "imageView":
		if _, started := r.calls[item.ID]; !started {
			if err := r.emitCall(item.ID, tools.ViewToolName, marshal(map[string]string{"file_path": item.Path})); err != nil {
				return err
			}
		}
		err = r.emitResult(item.ID, "", failed)
	case "mcpToolCall":
		var parts []string
		var data, mime string
		if item.Result != nil {
			for _, c := range item.Result.Content {
				if c.Type == "text" {
					parts = append(parts, c.Text)
				} else if c.Type == "image" && data == "" {
					data, mime = c.Data, c.MimeType
				}
			}
		}
		if item.Error != nil {
			failed, parts = true, []string{item.Error.Message}
		}
		err = r.t.Emit(Event{Type: EventToolResult, ID: item.ID, Name: r.calls[item.ID][0], Output: strings.Join(parts, "\n"), IsError: failed, Data: data, MimeType: mime})
	case "webSearch":
		err = r.emitResult(item.ID, "Searched the web", failed)
	}
	return err
}
