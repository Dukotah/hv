//go:build windows

package session

// ptyrunner_other.go is the Windows half of the handoff seam, and its whole job
// is to fail in a way that tells the truth.
//
// There is no in-place re-exec on Windows. The mechanism the Unix side relies
// on is execve, which replaces a process image while keeping the pid, the
// children and the open descriptors; Windows has no equivalent — CreateProcess
// always makes a NEW process.
//
// That does not make a handoff impossible. A ConPTY survives the process that
// created it for as long as some other process holds its signal pipe, so a
// daemon could pass each pane's pipes to a successor (internal/winconpty
// measures this; docs/ADR-002-windows-upgrade.md is the design). What is
// missing is this file's half: a runner that owns its ConPTY and can fence its
// output pump, the way ptyrunner_unix.go fences a PTY. pane.Start's ConPTY
// cannot be fenced, for the reason handoff.go gives.
//
// Until that runner exists, every entry point here refuses. A Windows daemon
// still runs panes perfectly well; it simply cannot survive its own restart,
// and `hv upgrade` says so instead of appearing to work.

import (
	"os"

	"github.com/Dukotah/hv/internal/pane"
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
