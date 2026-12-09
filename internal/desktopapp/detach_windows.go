package desktopapp

import "os/exec"

// detach does nothing: Crush Desktop is built for macOS and Linux only.
func detach(*exec.Cmd) {}
