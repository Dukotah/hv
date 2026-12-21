// Package platform holds the few process and path differences between
// Windows, macOS and Linux that hv cannot avoid, so the rest of the code does
// not branch on runtime.GOOS.
//
// The one that matters most is killing a process tree. A coding agent such as
// `claude` is a node process that starts more node processes and tool
// subprocesses; ending only the direct child (which is all exec.Cmd's
// Process.Kill and CommandContext do) leaves the rest running in the user's
// worktree. [DetachedSysProcAttr] starts a child so that its tree can be named
// later, and [KillProcessTree] ends that tree.
package platform

import (
	"os"
	"runtime"
	"strings"
	"syscall"
)

// Windows is true when hv is built for Windows. It is a constant, so a branch
// on it costs nothing on the other platforms.
const Windows = runtime.GOOS == "windows"

// DetachedSysProcAttr returns the exec.Cmd.SysProcAttr that starts a child as
// the root of a tree [KillProcessTree] can end as a whole: its own process
// group on POSIX (setpgid, so its process group id is its pid), and a new
// process group on Windows. Set it before Start.
func DetachedSysProcAttr() *syscall.SysProcAttr { return detachedSysProcAttr() }

// KillProcessTree asks pid and every process below it to end.
//
// On POSIX it sends SIGTERM to pid's process group when pid leads one (as a
// child started with [DetachedSysProcAttr] or setsid does) and to pid alone
// otherwise: signalling the group of a process that merely belongs to someone
// else's group would hit that someone, which may be hv itself. SIGTERM only;
// a caller that must be sure escalates after a grace period. On Windows there
// is no group signal, so it runs `taskkill /T /F`, which walks the children
// and terminates them outright.
//
// A process that is already gone is not an error, and a pid <= 0 does nothing.
func KillProcessTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	return killProcessTree(pid)
}

// ProcessAlive reports whether pid names a running process. A pid <= 0 is never
// alive. On Linux a zombie waiting to be reaped is not alive either.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return processAlive(pid)
}

// IsWSL reports whether hv is a Linux process running under the Windows
// Subsystem for Linux, whose kernel names Microsoft in /proc/version.
func IsWSL() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	b, err := os.ReadFile("/proc/version")
	return err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft")
}

// TranslatePath turns a Windows drive path (C:\work\repo or C:/work/repo)
// into the path WSL mounts it at (/mnt/c/work/repo), so a path copied from
// Windows works for hv running under WSL. Outside WSL, and for anything that
// is not a drive path, it returns p unchanged.
func TranslatePath(p string) string {
	if !IsWSL() {
		return p
	}
	return wslPath(p)
}

// wslPath is TranslatePath's rewrite without the WSL check, so it can be
// tested on any OS.
func wslPath(p string) string {
	if len(p) < 2 || p[1] != ':' || !isASCIILetter(p[0]) {
		return p
	}
	rest := strings.ReplaceAll(p[2:], `\`, "/")
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	return "/mnt/" + strings.ToLower(p[:1]) + rest
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
