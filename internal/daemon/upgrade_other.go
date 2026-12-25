//go:build windows

package daemon

// upgrade_other.go is the Windows answer, and for now the answer is no.
//
// The Unix mechanism is execve: replace the process image, keep the pid, keep
// the children, keep the open descriptors. Windows has no equivalent:
// CreateProcess always makes a new process. An earlier version of this comment
// went on to say that a ConPTY cannot be moved to another process either. That
// is wrong, and internal/winconpty measures it: a pseudoconsole's conhost, and
// the agent attached to it, stay alive for as long as any process holds its
// signal pipe, so a daemon can hand its panes to a successor by duplicating
// three pipe handles per pane before it exits. docs/ADR-002-windows-upgrade.md
// has the evidence and the design.
//
// What does not exist yet is the daemon side of that: a ConPTY runner whose
// output can be fenced, a handoff that carries handles instead of descriptor
// numbers, and an `hv upgrade` whose success means "a new pid adopted every
// pane" rather than "the same pid". Until it does, this refuses. The failure
// mode this file exists to prevent is an `hv upgrade` on Windows that appears to
// succeed and silently kills every agent, or one that appears to succeed and
// does nothing at all.

const windowsReason = "hv upgrade cannot yet reload the daemon on Windows without stopping its agents: " +
	"there is no execve here, and handing each ConPTY to a new daemon process is designed but not built (issue #55). " +
	"`hv restart` reloads it now: it stops every agent, starts the new daemon and brings each one back in its folder " +
	"with its Claude conversation continued; a turn in progress and the pane's scrollback are lost. " +
	"Under WSL, `hv upgrade` keeps the agents running."

func newUpgrader(UpgradeConfig) Upgrader { return unsupportedUpgrader{reason: windowsReason} }
