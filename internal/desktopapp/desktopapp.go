// Package desktopapp finds and opens Crush Desktop, which replaced Crush's
// terminal interface: `crush` without a command and the Pocket Agents
// launcher both open it.
package desktopapp

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Command is the desktop app's launcher, which desktop/install.sh puts in
// ~/.local/bin.
const Command = "crush-desktop"

// macBundle is the app's program inside its macOS bundle.
const macBundle = "Crush Desktop.app/Contents/MacOS/Crush Desktop"

// ErrNotInstalled says Crush Desktop was not found.
var ErrNotInstalled = errors.New("Crush Desktop isn't installed on this computer. " +
	"Install it with desktop/install-mac.sh on a Mac, or desktop/tests/build.sh then desktop/install.sh on Linux (see desktop/README.md)")

// fallbacks are the places Find looks when the launcher is not on PATH: a
// service's short PATH often lacks ~/.local/bin, and on macOS the app may
// be installed without the launcher. Tests replace it.
var fallbacks = func() []string {
	var places []string
	home, _ := os.UserHomeDir()
	if home != "" {
		places = append(places, filepath.Join(home, ".local", "bin", Command))
	}
	if runtime.GOOS == "darwin" {
		places = append(places, filepath.Join("/Applications", macBundle))
		if home != "" {
			places = append(places, filepath.Join(home, "Applications", macBundle))
		}
	}
	return places
}

// Find returns the program that opens Crush Desktop: crush-desktop on PATH,
// else ~/.local/bin/crush-desktop, else (macOS) the app bundle's program in
// /Applications or ~/Applications.
func Find() (string, error) {
	if path, err := exec.LookPath(Command); err == nil {
		return path, nil
	}
	for _, place := range fallbacks() {
		if st, err := os.Stat(place); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
			return place, nil
		}
	}
	return "", ErrNotInstalled
}

// Cmd builds the command that opens Crush Desktop with args, in dir, with
// env added to this process's environment. The app reads the flags Crush
// always took (--cwd, --session, --continue, --data-dir, --debug, --host)
// plus --project and --new-chat. Started, it runs in a session of its own,
// so it outlives the terminal or service that opened it; an app already
// running takes the request over and the new process exits.
func Cmd(dir string, env []string, args ...string) (*exec.Cmd, error) {
	path, err := Find()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	detach(cmd)
	return cmd, nil
}

// Open starts Crush Desktop as Cmd describes and returns once it started.
func Open(dir string, env []string, args ...string) error {
	cmd, err := Cmd(dir, env, args...)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
