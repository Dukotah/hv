//go:build windows

package session

// ptyrunner_other.go is the Windows half of the handoff seam, and its whole job
// is to fail in a way that tells the truth.
//
// There is no in-place re-exec on Windows. The mechanism the Unix side relies
// on is execve, which replaces a process image while keeping the pid, the
// children and the open descriptors; Windows has no equivalent — CreateProcess
// always makes a NEW process, and a ConPTY is bound to the process that created
// it (the pseudoconsole handle cannot be reassigned, and the child is attached
// to it through PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE at creation time). So a
// Windows daemon cannot hand a running agent to a replacement of itself at all:
// whatever the new process did, the agent would be a different process.
//
// Rather than pretend, every entry point here refuses with that reason. A
// Windows daemon still runs panes perfectly well; it simply cannot survive its
// own restart, and `hv upgrade` says so instead of appearing to work.

import (
	"os"

	"github.com/Dukotah/hv/internal/hv/pane"
)

func handoffSupported() bool { return false }

// startPTYRunner is pane.Start on Windows. The panes are ordinary and fully
// functional; they are simply not handoff-capable, and PrepareHandoff refuses
// them by name (ErrNotHandoffCapable) rather than quietly dropping them.
func startPTYRunner(cfg pane.Config) (Runner, error) { return pane.Start(cfg) }

func adoptPTYRunner(pane.PaneBackend, int, int, int) (Runner, error) {
	return nil, ErrHandoffUnsupportedPlatform
}

func inheritable(*os.File) (int, error) { return 0, ErrHandoffUnsupportedPlatform }

func restoreCloexec(*os.File) {}
