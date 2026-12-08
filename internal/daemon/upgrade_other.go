//go:build windows

package daemon

// upgrade_other.go is the Windows answer, and the answer is no.
//
// This is not a gap waiting to be filled in. The Unix mechanism is execve:
// replace the process image, keep the pid, keep the children, keep the open
// descriptors. Windows has no equivalent — CreateProcess always produces a new
// process — and even if it did, a ConPTY cannot be moved: the pseudoconsole is
// owned by the process that created it, and the child is bound to it through
// PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE at creation time. So a replacement hv
// could at best RESPAWN the agents, and an agent that was respawned has lost
// its conversation, its tool state and its half-finished edit, which is the
// whole thing the user was trying not to lose.
//
// Saying so is the deliverable. The failure mode this file exists to prevent is
// an `hv upgrade` on Windows that appears to succeed and silently kills every
// agent, or one that appears to succeed and does nothing at all.

const windowsReason = "hv cannot restart its daemon without restarting its agents on Windows: " +
	"there is no execve to replace a process image in place, and a ConPTY is owned by the " +
	"process that created it, so a replacement daemon would necessarily be running different " +
	"processes. Close your panes first, or run the daemon under WSL, where the upgrade is in place."

func newUpgrader(UpgradeConfig) Upgrader { return unsupportedUpgrader{reason: windowsReason} }
