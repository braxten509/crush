package cliagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

// Claude reports a command it moved to the background with a task ID;
// its result carries Crush's background flag.
func TestClaudeFlagsBackgroundedCommand(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
read -r _; read -r _
echo '{"type":"system","subtype":"init","session_id":"s1"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"sleep 60"}},{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"ls"}}]}}'
echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"Command was manually backgrounded by user with ID: b1."}]},"tool_use_result":{"stdout":"","backgroundTaskId":"b1","backgroundedByUser":true}}'
echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"file"}]},"tool_use_result":{"stdout":"file"}}'
echo '{"type":"result","subtype":"success"}'
cat >/dev/null
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	background := map[string]bool{}
	m := &Model{Kind: config.TypeClaudeCode, ID: "m", Dir: dir}
	require.NoError(t, m.Run(t.Context(), Turn{Prompt: "hi", Emit: func(e Event) error {
		if e.Type == EventToolResult {
			var meta tools.BashResponseMetadata
			require.NoError(t, json.Unmarshal([]byte(e.Metadata), &meta))
			background[e.ID] = meta.Background
		}
		return nil
	}}))
	require.Equal(t, map[string]bool{"t1": true, "t2": false}, background)
}

// Claude announcing a backgrounded task updates LastBackground right away so
// its process shows up immediately instead of waiting for the age threshold.
func TestClaudeBackgroundTaskUpdatesLastBackground(t *testing.T) {
	lastBackground.Store(0)
	dir := t.TempDir()
	script := `#!/bin/sh
read -r _; read -r _
echo '{"type":"system","subtype":"init","session_id":"s1"}'
echo '{"type":"system","subtype":"task_started","task_id":"b1","task_type":"local_bash","is_backgrounded":true}'
echo '{"type":"result","subtype":"success"}'
cat >/dev/null
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := &Model{Kind: config.TypeClaudeCode, ID: "m", Dir: dir}
	require.NoError(t, m.Run(t.Context(), Turn{Prompt: "hi", Emit: func(Event) error { return nil }}))
	require.False(t, LastBackground().IsZero(), "backgrounded Claude tasks must update LastBackground immediately")
}

// Claude Code starts with its auto-background wait at 2 minutes, so a long
// command moves to the background instead of holding the turn.
func TestClaudeStartsWithTwoMinuteAutoBackground(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env")
	script := `#!/bin/sh
env > "` + envFile + `"
read -r _; read -r _
echo '{"type":"system","subtype":"init","session_id":"s1"}'
echo '{"type":"result","subtype":"success"}'
cat >/dev/null
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := &Model{Kind: config.TypeClaudeCode, ID: "m", Dir: dir}
	require.NoError(t, m.Run(t.Context(), Turn{Prompt: "hi", Emit: func(Event) error { return nil }}))
	got, err := os.ReadFile(envFile)
	require.NoError(t, err)
	require.Contains(t, string(got), "\nCLAUDE_CODE_AUTO_BACKGROUND_TIMEOUT_MS=120000\n")
}

// A kept Claude or Codex process started without a chat's tracking
// environment (or without instructions on Claude) must not be reused by a
// turn that requires them, while edits to instruction text keep the process.
func TestKeptCLIDoesNotReuseMismatchedEnvOrInstructions(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		dir := t.TempDir()
		starts := filepath.Join(dir, "starts")
		script := `#!/bin/sh
echo start >> "` + starts + `"
read -r _
while read -r _; do
	echo '{"type":"system","subtype":"init","session_id":"s1"}'
	echo '{"type":"result","subtype":"success","result":"ok"}'
done
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755))
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		sid := "claude-env-key"
		t.Cleanup(func() { _ = CloseForLock(sid) })
		m := &Model{Kind: config.TypeClaudeCode, ID: "m", Dir: t.TempDir()}
		run := func(env []string, instructions string) {
			require.NoError(t, m.Run(t.Context(), Turn{
				SessionID:    sid,
				Prompt:       "hi",
				Resume:       "s1",
				Env:          env,
				Instructions: instructions,
				Emit:         func(Event) error { return nil },
			}))
		}
		tracking := []string{"CRUSH_TASKS_DIR=/tmp/t", "CRUSH_SESSION_ID=" + sid}

		run(nil, "")              // Start #1: missing tracking env and instructions.
		run(tracking, "")         // Start #2: tracking env added, still no instructions.
		run(tracking, "rules v1") // Start #3: instructions added.
		run(tracking, "rules v2") // Reuses #3: instruction text edit must keep process.

		data, err := os.ReadFile(starts)
		require.NoError(t, err)
		require.Equal(t, "start\nstart\nstart\n", string(data))
	})

	t.Run("codex", func(t *testing.T) {
		dir := t.TempDir()
		starts := filepath.Join(dir, "starts")
		script := `#!/bin/sh
echo start >> "` + starts + `"
while IFS= read -r line; do
	case "$line" in
		*'"method":"initialize"'*)
			echo '{"id":"1","result":{}}'
			;;
		*'"method":"hooks/list"'*)
			echo '{"id":"hooks","result":{"data":[]}}'
			;;
		*'"method":"thread/start"'*|*'"method":"thread/resume"'*)
			echo '{"id":"2","result":{"thread":{"id":"th1"}}}'
			;;
		*'"method":"turn/start"'*)
			echo '{"id":"3","result":{"turn":{"id":"tu1"}}}'
			echo '{"method":"turn/completed","params":{"turn":{"id":"tu1","status":"completed"}}}'
			;;
	esac
done
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755))
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		sid := "codex-env-key"
		t.Cleanup(func() { _ = CloseForLock(sid) })
		m := &Model{Kind: config.TypeCodexCLI, ID: "m", Dir: t.TempDir()}
		run := func(env []string) {
			require.NoError(t, m.Run(t.Context(), Turn{
				SessionID: sid,
				Prompt:    "hi",
				Resume:    "th1",
				Env:       env,
				Emit:      func(Event) error { return nil },
			}))
		}
		tracking := []string{"CRUSH_TASKS_DIR=/tmp/t", "CRUSH_SESSION_ID=" + sid}

		run(nil)      // Start #1: missing tracking env.
		run(tracking) // Start #2: tracking env added.
		run(tracking) // Reuses #2.

		data, err := os.ReadFile(starts)
		require.NoError(t, err)
		require.Equal(t, "start\nstart\n", string(data))
	})
}
