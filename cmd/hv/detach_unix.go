//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// detach puts the daemon in its own session, so it survives the terminal that
// started it. Without Setsid the daemon is in this process's process group and
// a SIGHUP on terminal close — or any group-wide signal — takes the user's
// agents down with the window they happened to be started from.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
