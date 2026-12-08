//go:build !windows

package pane

import (
	"syscall"

	"github.com/Dukotah/hv/internal/platform"
)

// paneSysProcAttr gives the child its own session with the PTY slave as its
// controlling terminal.
//
// xpty wires the slave to the child's stdio but sets no SysProcAttr at all, and
// that is not enough. TIOCSWINSZ on the master signals SIGWINCH to the
// foreground process group of the terminal's session — so without Setsid +
// Setctty there is no such session, nothing is signalled, and the program never
// learns it was resized. It would render at its original size forever while hv's
// grid said otherwise.
//
// Ctty is 0 because xpty puts the slave on the child's stdin, and Ctty indexes
// the child's file descriptors, not the parent's.
//
// Setsid also makes the child a process-group leader, which is what lets
// [killTree] take down the agent's whole node subprocess tree with one signal
// instead of orphaning it.
func paneSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
}

// killPaneTree signals the pane's child and its descendants, and REFUSES to
// signal a process group the pane does not own.
//
// internal/platform.KillProcessTree resolves the pid's process group and signals
// the whole group, which is exactly right for a child that [paneSysProcAttr]
// gave its own session. But if that child is NOT a group leader — Setctty failed
// because the slave was not a tty, a future caller supplied its own
// SysProcAttr, or a platform quietly ignored Setsid — then its group is hv's
// own, and a group kill would take down hv, its parent shell, and, under
// `go test`, the developer's whole session. That is not a hypothetical cost of
// a wrong guess; it is the kind of thing that only happens once.
//
// So the group is signalled only when the child really is its leader, and
// otherwise the child alone is signalled and its descendants are left to the
// PTY closing underneath them.
func killPaneTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		// The child is already gone (ESRCH). Nothing to signal, and nothing
		// about that is a teardown failure.
		return nil
	}
	if pgid != pid {
		return syscall.Kill(pid, syscall.SIGTERM)
	}
	return platform.KillProcessTree(pid)
}
