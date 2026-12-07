//go:build !windows

package platform

import "syscall"

// detachedSysProcAttr makes the child a process-group leader (setpgid). With the child's PGID
// equal to its PID, KillProcessTree can signal the whole group with a single negative-pid kill.
func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree signals the child's process group, falling back to the bare pid if the
// child never became a group leader. SIGTERM lets the tree shut down cleanly; the caller's
// WaitDelay escalates to SIGKILL if anything ignores it.
func killProcessTree(pid int) error {
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		pgid = pid
	}
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		// Group gone or never formed — try the single process directly.
		return syscall.Kill(pid, syscall.SIGTERM)
	}
	return nil
}
