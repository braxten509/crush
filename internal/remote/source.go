package remote

import (
	"context"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/agent"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/question"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/workspace"
)

// Source is everything the server reads from and asks of the running
// workspace, besides the app's actions.
type Source interface {
	Events(ctx context.Context) <-chan pubsub.Event[tea.Msg]
	ListMessages(ctx context.Context, sessionID string) ([]message.Message, error)
	GetSession(ctx context.Context, sessionID string) (session.Session, error)
	SaveSession(ctx context.Context, sess session.Session) (session.Session, error)
	AgentIsSessionBusy(sessionID string) bool
	// AgentQueuedPromptFiles lists the waiting prompts, each with the files
	// sent along.
	AgentQueuedPromptFiles(sessionID string) []message.QueuedPrompt

	PendingPermission() (permission.PermissionRequest, bool)
	PermissionGrant(perm permission.PermissionRequest) bool
	PermissionGrantPersistent(perm permission.PermissionRequest) bool
	PermissionDeny(perm permission.PermissionRequest) bool
	PermissionSkipRequests() bool

	PendingQuestion() (question.Request, bool)
	QuestionAnswerRequest(id, sessionID string, answers []question.Answer) bool
	QuestionCancelRequest(id, sessionID string) bool

	Config() *config.Config
	WorkingDir() string

	Tasks(sessionID string) []agent.Task
	Processes() []agent.Process
	// HasRunningWork reports sub-agents or background jobs (not services)
	// still running for the session; their results bring more turns.
	HasRunningWork(sessionID string) bool
	StopTask(id string) error
	KillProcess(pid int) error
	Limits(kind catwalk.Type, model string) []cliagent.Limit
	CanBackground(kind catwalk.Type) bool
}

// NewSource wraps an in-process workspace. Sharing works only in-process:
// sub-agents, questions from `crush ask` and Ctrl+B live there.
func NewSource(ws *workspace.AppWorkspace) Source {
	return appSource{ws}
}

type appSource struct {
	*workspace.AppWorkspace
}

func (a appSource) Events(ctx context.Context) <-chan pubsub.Event[tea.Msg] {
	return a.App().Events(ctx)
}

func (a appSource) PendingPermission() (permission.PermissionRequest, bool) {
	if p, ok := a.App().Permissions.(interface {
		Pending() (permission.PermissionRequest, bool)
	}); ok {
		return p.Pending()
	}
	return permission.PermissionRequest{}, false
}

func (a appSource) PendingQuestion() (question.Request, bool) {
	if q, ok := a.App().Questions.(interface {
		Pending() (question.Request, bool)
	}); ok {
		return q.Pending()
	}
	return question.Request{}, false
}

// PendingQuestions returns every waiting question batch, oldest first:
// chats in one folder can each have a form open.
func (a appSource) PendingQuestions() []question.Request {
	if q, ok := a.App().Questions.(interface{ PendingAll() []question.Request }); ok {
		return q.PendingAll()
	}
	if r, ok := a.PendingQuestion(); ok {
		return []question.Request{r}
	}
	return nil
}

// pendingQuestionFor returns the batch waiting in sessionID, if any. A
// source that lists every batch is searched; one that knows only a single
// batch is asked for that.
func pendingQuestionFor(src Source, sessionID string) (question.Request, bool) {
	if sessionID == "" {
		return question.Request{}, false
	}
	if all, ok := src.(interface{ PendingQuestions() []question.Request }); ok {
		for _, r := range all.PendingQuestions() {
			if r.SessionID == sessionID {
				return r, true
			}
		}
		return question.Request{}, false
	}
	if r, ok := src.PendingQuestion(); ok && r.SessionID == sessionID {
		return r, true
	}
	return question.Request{}, false
}

func (a appSource) QuestionAnswerRequest(id, sessionID string, answers []question.Answer) bool {
	return a.App().Questions.AnswerRequest(id, sessionID, answers)
}

func (a appSource) QuestionCancelRequest(id, sessionID string) bool {
	return a.App().Questions.CancelRequest(id, sessionID)
}

func (a appSource) Tasks(sessionID string) []agent.Task { return agent.SessionTasks(sessionID) }
func (a appSource) Processes() []agent.Process          { return agent.BackgroundProcesses() }
func (a appSource) HasRunningWork(sessionID string) bool {
	return agent.SessionHasRunningWork(sessionID)
}
func (a appSource) StopTask(id string) error  { return agent.StopTask(id) }
func (a appSource) KillProcess(pid int) error { return agent.KillProcess(pid) }

func (a appSource) Limits(kind catwalk.Type, model string) []cliagent.Limit {
	return cliagent.Limits(kind, model)
}

func (a appSource) CanBackground(kind catwalk.Type) bool { return cliagent.CanBackground(kind) }
