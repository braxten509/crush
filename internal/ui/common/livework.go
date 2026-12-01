package common

import (
	"context"
	"log/slog"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/agent"
	"github.com/charmbracelet/crush/internal/agent/cliagent"
	"github.com/charmbracelet/crush/internal/workspace"
)

// Shared means this window runs its chats on the project's engine
// (engine-design.md 5.13), so the agent globals in this process are empty:
// helpers, jobs and limits are read through the workspace instead. A window
// that works alone keeps reading the globals, exactly as before.
func (c *Common) Shared() bool {
	_, ok := c.Workspace.(*workspace.ClientWorkspace)
	return ok
}

func (c *Common) liveWork() workspace.LiveWork {
	if !c.Shared() {
		return nil
	}
	lw, _ := c.Workspace.(workspace.LiveWork)
	return lw
}

// BackgroundJobs lists the background processes the window's row shows:
// every one in this process when working alone (as before), the shown
// chat's on the engine when shared.
func (c *Common) BackgroundJobs(ctx context.Context, sessionID string) []agent.Process {
	lw := c.liveWork()
	if lw == nil {
		return agent.RunningProcesses()
	}
	if sessionID == "" {
		return nil
	}
	procs, err := lw.Jobs(ctx, sessionID)
	if err != nil {
		slog.Debug("Failed to list the chat's jobs", "session_id", sessionID, "error", err)
		return nil
	}
	return procs
}

// StopChat ends everything chat sessionID runs: its reply, its helpers
// (and theirs) and their background jobs. The chat is being closed.
func (c *Common) StopChat(sessionID string) {
	if s, ok := c.Workspace.(interface{ StopChat(string) }); ok {
		s.StopChat(sessionID)
	}
}

// KillJob stops a background process for the user; its agent is told the
// user stopped it.
func (c *Common) KillJob(ctx context.Context, p agent.Process) error {
	if lw := c.liveWork(); lw != nil {
		return lw.KillJob(ctx, p.Session, p)
	}
	return agent.StopBackgroundProcess(p)
}

// EndJob ends a background process as a clean-up, not as the user's stop
// of that one process: when working alone its agent is not told the user
// stopped it.
func (c *Common) EndJob(ctx context.Context, p agent.Process) error {
	if lw := c.liveWork(); lw != nil {
		return lw.KillJob(ctx, p.Session, p)
	}
	return agent.EndBackgroundProcess(p)
}

// StopHelper stops a sub-agent.
func (c *Common) StopHelper(ctx context.Context, t agent.Task) error {
	if lw := c.liveWork(); lw != nil {
		return lw.StopHelper(ctx, t.SessionID, t.ID)
	}
	return agent.StopTask(t.ID)
}

// RefreshCLILimits brings the AI tools' usage limits up to date in this
// process's limits cache, which every limits view reads: fetched here when
// working alone (force skips the refresh interval), copied from the
// engine's reading when shared. It reports whether the cache changed.
func (c *Common) RefreshCLILimits(ctx context.Context, kind catwalk.Type, force bool) (bool, error) {
	lw := c.liveWork()
	if lw == nil {
		if force {
			return true, cliagent.RefreshLimitsNow(ctx, kind)
		}
		return cliagent.RefreshLimits(ctx, kind), nil
	}
	all, err := lw.CLILimits(ctx)
	if err != nil {
		return false, err
	}
	changed := false
	for _, l := range all {
		if l.Error != "" && catwalk.Type(l.Kind) == kind && l.Account == "" && len(l.Windows) == 0 {
			err = errorText(l.Error)
		}
		limits := make([]cliagent.Limit, 0, len(l.Windows))
		for _, w := range l.Windows {
			limits = append(limits, cliagent.Limit{Name: w.Name, Used: w.Used, ResetsAt: w.ResetsAt, Model: w.Model})
		}
		if cliagent.StoreAccountLimitsAt(catwalk.Type(l.Kind), l.Account, limits, l.Refills, l.RefillExpiresAt, l.ReadAt) {
			changed = true
		}
	}
	return changed, err
}

type errorText string

func (e errorText) Error() string { return string(e) }
