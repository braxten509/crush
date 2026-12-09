//go:build !windows

package desktopapp

import (
	"os/exec"
	"syscall"
)

// detach starts the app in a session of its own, so closing the terminal
// that ran `crush` does not hang it up.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
