// Package platform centralizes the handful of OS differences Overseer needs to run
// natively across Windows, macOS and Linux without scattering runtime.GOOS checks through
// the codebase. Ported from the equivalent helpers in PewDiePie's Odysseus
// (core/platform_compat.py) and adapted to Go's os/exec model.
//
// The headline reason this exists: Overseer spawns `claude` (which itself spawns a node
// process tree and tool subprocesses) inside throwaway worktrees. exec.CommandContext only
// kills the direct child on cancel/rate-limit, leaving the rest of the tree orphaned in the
// worktree. DetachedSysProcAttr + KillProcessTree let the conductor tear the whole tree down.
package platform

import (
	"os"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

// Windows reports, at compile time, whether the target OS is Windows. runtime.GOOS is a
// constant, so this folds away in dead-code elimination on non-Windows builds.
const Windows = runtime.GOOS == "windows"

// DetachedSysProcAttr returns the SysProcAttr that places a spawned child in its own process
// group (POSIX) or process group on Windows, so the whole descendant tree can be killed
// together later via KillProcessTree. Assign it to exec.Cmd.SysProcAttr before Start.
func DetachedSysProcAttr() *syscall.SysProcAttr { return detachedSysProcAttr() }

// KillProcessTree terminates pid and all of its descendants. On POSIX it signals the child's
// process group; on Windows it shells out to `taskkill /T /F`, which walks the child tree
// (Windows has no process-group signalling). Best-effort: a missing/already-dead process is
// not an error. A non-positive pid is a no-op.
func KillProcessTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	return killProcessTree(pid)
}

// IsWSL reports whether the process is running inside Windows Subsystem for Linux. Used to
// decide whether Windows-style paths handed to Overseer need translating to /mnt/<drive>.
func IsWSL() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(data)), "microsoft")
}

var winDriveRe = regexp.MustCompile(`^([a-zA-Z]):(.*)`)

// TranslatePath converts a Windows-style path (C:\foo or C:/foo) to its WSL mount form
// (/mnt/c/foo) when running under WSL. Outside WSL, or for paths that aren't Windows-drive
// paths, it returns the input unchanged. This lets a user paste a Windows repo path into
// Overseer running in WSL and have git find it.
func TranslatePath(p string) string {
	if p == "" || !IsWSL() {
		return p
	}
	p = strings.ReplaceAll(p, `\`, "/")
	m := winDriveRe.FindStringSubmatch(p)
	if m == nil {
		return p
	}
	drive := strings.ToLower(m[1])
	rest := m[2]
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	return "/mnt/" + drive + rest
}
