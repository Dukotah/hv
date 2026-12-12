package hook

import (
	"os"
	"strings"

	"github.com/Dukotah/hv/internal/agents"
)

// procRoot is /proc, and hookParentPID is where the ancestor walk starts.
// Both are variables so the walk can be tested against a fixture rather than
// against whatever process tree the test binary happens to sit in.
var (
	procRoot      = "/proc"
	hookParentPID = os.Getppid
)

// agentAncestorNames are the process names a coding agent runs under. A hook
// runs as a descendant of its agent (Claude Code spawns the command through a
// shell, or directly in exec form), so the nearest ancestor with one of these
// names IS the session's process. Every agent hv knows (internal/agents) is
// here, plus the JavaScript runtimes the npm-installed ones run under, so a
// hook from any of them is tied to its process, not only Claude Code's. Python
// is deliberately absent: hook scripts are often Python themselves, and the
// walk would stop at the script instead of the agent.
var agentAncestorNames = append(agents.Executables(), "node", "bun", "deno")

// agentProcess walks up from the hook process looking for the agent that
// spawned it, and returns its pid and boot-relative start time.
//
// Why bother, when the payload has a session id: a pid is what lets a reader
// tell a dead session's state file from a live one WITHOUT asking the daemon,
// and it is a second join key for fleet.Merge (whose documented Phase 1 gap is
// that a background session has no reachable pid at all). It is best effort by
// design — 0, 0 off Linux, or when /proc is unreadable, or when no ancestor
// looks like an agent — and nothing downstream may require it.
//
// It never walks more than maxWalk levels, so a cycle or a pathological
// hierarchy cannot turn a hook into a hang.
func agentProcess() (pid int, startTicks int64) {
	const maxWalk = 16
	cur := hookParentPID()
	for i := 0; i < maxWalk && cur > 1; i++ {
		comm, ok := procComm(cur)
		if !ok {
			return 0, 0
		}
		if isAgentComm(comm) {
			ticks, _ := procStartTicks(cur)
			return cur, ticks
		}
		ppid, _, ok := procStat(cur)
		if !ok || ppid == cur {
			return 0, 0
		}
		cur = ppid
	}
	return 0, 0
}

// ProcessStart is pid's boot-relative start time, the same value an Entry's
// StartTicks holds. ok is false when the process is gone or cannot be read
// (always off Linux and Windows). A pid with a different start time than one
// recorded earlier is a different process that reused the number.
func ProcessStart(pid int) (ticks int64, ok bool) {
	if pid <= 0 {
		return 0, false
	}
	return procStartTicks(pid)
}

// ParentPID is pid's parent, where the platform can say.
func ParentPID(pid int) (int, bool) {
	if pid <= 0 {
		return 0, false
	}
	ppid, _, ok := procStat(pid)
	return ppid, ok && ppid > 0 && ppid != pid
}

func isAgentComm(comm string) bool {
	comm = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(comm)), ".exe")
	for _, n := range agentAncestorNames {
		if comm == n {
			return true
		}
	}
	return false
}
