package cliagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A helper AGY starts is listed once the turn's log names it, with the name
// its start gave it, and ends once its own log ends with a final answer.
// Helpers the log named before the turn began are not the turn's.
func TestAGYHelperWatchFollowsTheLogs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	add := func(path string, steps ...map[string]any) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		defer f.Close()
		for _, step := range steps {
			line, err := json.Marshal(step)
			require.NoError(t, err)
			_, err = f.Write(append(line, '\n'))
			require.NoError(t, err)
		}
	}
	created := func(id string) map[string]any {
		helper, err := json.MarshalIndent(map[string]any{"conversationId": id, "logAbsoluteUri": "file://" + agyLogPath(id)}, "", "  ")
		require.NoError(t, err)
		return map[string]any{"type": "GENERIC", "created_at": "2026-12-04T19:13:03Z",
			"content": "Created the following subagent:\n" + string(helper) + "\nThe subagent will send you a message when it has completed its task."}
	}
	turnLog, helperLog := agyLogPath("turn"), agyLogPath("helper")

	add(turnLog, created("earlier"))
	info, err := os.Stat(turnLog)
	require.NoError(t, err)
	w := newAGYHelperWatch(turnLog, info.Size())
	now := time.Now()

	w.note(agyNote{call: "c1", names: []string{"Code Reviewer"}, at: now})
	require.Empty(t, w.step(now), "listed only once the log names it")

	w.note(agyNote{call: "c1", ended: true, at: now})
	add(turnLog, created("helper"))
	add(helperLog, map[string]any{"type": "PLANNER_RESPONSE", "tool_calls": []any{map[string]any{"name": "run_command"}}})
	changed := w.step(now)
	require.Len(t, changed, 1)
	require.Equal(t, "helper", changed[0].ID)
	require.Equal(t, "Code Reviewer", changed[0].Name)
	require.True(t, changed[0].Ended.IsZero(), "works while its log goes on")
	require.Equal(t, 1, w.running())

	add(helperLog, map[string]any{"type": "GENERIC", "content": "ran the command"})
	require.Empty(t, w.step(now), "a tool's result is more work")

	add(helperLog, map[string]any{"type": "PLANNER_RESPONSE", "content": "Review done."})
	changed = w.step(now)
	require.Len(t, changed, 1)
	require.Equal(t, "helper", changed[0].ID)
	require.False(t, changed[0].Ended.IsZero(), "a final answer ends it")
	require.Zero(t, w.running())
}
