package hook

import "github.com/Dukotah/hv/internal/hv/winproc"

// The Windows half of the ancestor walk. agentProcess is written against three
// questions — what is this pid called, who is its parent, when did it start —
// and on Linux /proc answers them. Here a Toolhelp snapshot answers the first
// two and a process handle the third.
//
// Before this file existed all three answered "unknown" on Windows, so a hook
// report never carried a pid, a reader could not tell a dead session's state
// file from a live one except by age, and a stale "needs input" lingered for
// the full two-hour MaxAge.
//
// The snapshot is taken per question rather than cached: a hook process lives
// for one event and asks at most a few dozen questions, and a cache with a
// lifetime would be a second thing to get wrong.

func procComm(pid int) (string, bool) {
	e, ok := lookup(pid)
	if !ok {
		return "", false
	}
	return e.Name, true
}

func procStat(pid int) (ppid int, startTicks int64, ok bool) {
	e, found := lookup(pid)
	if !found {
		return 0, 0, false
	}
	// A process whose handle cannot be opened still has a parent worth walking
	// to; only the start time is lost.
	if d, ok := winproc.Query(pid); ok {
		startTicks = d.Ticks
	}
	return e.PPID, startTicks, true
}

// procStartTicks is the liveness check behind Entry.ProcessLive, so it must say
// "not ok" for a process that is gone — which is what a failed Query means.
func procStartTicks(pid int) (int64, bool) {
	d, ok := winproc.Query(pid)
	if !ok {
		return 0, false
	}
	return d.Ticks, true
}

func lookup(pid int) (winproc.Entry, bool) {
	snap, err := winproc.Snapshot()
	if err != nil {
		return winproc.Entry{}, false
	}
	for _, e := range snap {
		if e.PID == pid {
			return e, true
		}
	}
	return winproc.Entry{}, false
}
