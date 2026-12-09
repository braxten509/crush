//go:build !windows

package desktopapp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeApp writes an executable named name in a new folder and returns its path.
func fakeApp(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	return path
}

// only makes places the sole fallbacks for the test.
func only(t *testing.T, places ...string) {
	t.Helper()
	old := fallbacks
	fallbacks = func() []string { return places }
	t.Cleanup(func() { fallbacks = old })
}

func TestFindPrefersTheLauncherOnPath(t *testing.T) {
	launcher := fakeApp(t, Command)
	t.Setenv("PATH", filepath.Dir(launcher))
	only(t, fakeApp(t, "other"))
	got, err := Find()
	require.NoError(t, err)
	require.Equal(t, launcher, got)
}

func TestFindFallsBackWhenNotOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	notExecutable := filepath.Join(t.TempDir(), "plain")
	require.NoError(t, os.WriteFile(notExecutable, nil, 0o644))
	bundle := fakeApp(t, "Crush Desktop")
	only(t, filepath.Join(t.TempDir(), "missing"), notExecutable, t.TempDir(), bundle)
	got, err := Find()
	require.NoError(t, err)
	require.Equal(t, bundle, got)
}

func TestFindSaysWhenNotInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	only(t, filepath.Join(t.TempDir(), "missing"))
	_, err := Find()
	require.ErrorIs(t, err, ErrNotInstalled)
	_, err = Cmd(t.TempDir(), nil)
	require.ErrorIs(t, err, ErrNotInstalled)
}

func TestCmdRunsTheAppDetachedInDirWithEnv(t *testing.T) {
	launcher := fakeApp(t, Command)
	t.Setenv("PATH", filepath.Dir(launcher))
	dir := t.TempDir()
	cmd, err := Cmd(dir, []string{"CRUSH_TEST_VAR=1"}, "--project", dir, "--new-chat")
	require.NoError(t, err)
	require.Equal(t, []string{launcher, "--project", dir, "--new-chat"}, cmd.Args)
	require.Equal(t, dir, cmd.Dir)
	require.Contains(t, cmd.Env, "CRUSH_TEST_VAR=1")
	require.NotNil(t, cmd.SysProcAttr)
	require.True(t, cmd.SysProcAttr.Setsid)
}

func TestOpenStartsTheApp(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "opened")
	launcher := filepath.Join(t.TempDir(), Command)
	require.NoError(t, os.WriteFile(launcher, []byte("#!/bin/sh\npwd > \"$CRUSH_TEST_MARK\"\necho \"$@\" >> \"$CRUSH_TEST_MARK\"\n"), 0o755))
	t.Setenv("PATH", filepath.Dir(launcher)+string(os.PathListSeparator)+"/bin:/usr/bin")
	require.NoError(t, Open(dir, []string{"CRUSH_TEST_MARK=" + mark}, "--continue"))
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(mark)
		return err == nil && len(data) > 0 && string(data[len(data)-1]) == "\n" && countLines(data) == 2
	}, 5*time.Second, 10*time.Millisecond)
	data, err := os.ReadFile(mark)
	require.NoError(t, err)
	real, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	require.Contains(t, []string{dir + "\n--continue\n", real + "\n--continue\n"}, string(data))
}

func countLines(data []byte) int {
	n := 0
	for _, b := range data {
		if b == '\n' {
			n++
		}
	}
	return n
}
