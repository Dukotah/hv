package main

import (
	"context"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/remote"
	"github.com/Dukotah/hv/internal/hv/session"
)

// paneScreen is the seam fleet.HarnessSource was built with and never given:
// a way to read the screen of an agent hv owns.
//
// Without it the only state hv has for an agent is Claude Code's own listing,
// which says busy or idle and nothing else — so an agent stopped at "Do you
// want to proceed?" and an agent that finished an hour ago looked the same, and
// a brand-new one that had never been asked anything was filed under FINISHED.
// With it, the harness rules read the bottom of the pane and say which.
//
// The join is the pid: a pane's child process IS the agent the process scan
// found. The session list is cached briefly because Scan asks once per agent
// and the answer is the same for all of them in one poll.
func paneScreen(mgr session.Manager) fleet.ScreenFunc {
	if mgr == nil {
		return nil
	}
	type ref struct {
		id   session.ID
		pane session.PaneID
	}
	var (
		mu    sync.Mutex
		at    time.Time
		byPID map[int]ref
	)
	lookup := func(ctx context.Context, pid int) (ref, bool) {
		mu.Lock()
		defer mu.Unlock()
		if byPID == nil || time.Since(at) > time.Second {
			list, err := mgr.List(ctx)
			if err != nil {
				return ref{}, false
			}
			byPID = make(map[int]ref, len(list))
			for _, in := range list {
				for _, p := range in.Panes {
					if p.Pid > 0 && !p.Exited {
						byPID[p.Pid] = ref{in.ID, p.ID}
					}
				}
			}
			at = time.Now()
		}
		r, ok := byPID[pid]
		return r, ok
	}
	return func(ctx context.Context, s fleet.Session) ([]string, bool) {
		if s.PID <= 0 {
			return nil, false
		}
		r, ok := lookup(ctx, s.PID)
		if !ok {
			return nil, false
		}
		raw, err := mgr.Snapshot(ctx, r.id, r.pane, 0)
		if err != nil {
			return nil, false
		}
		snap, err := pane.DecodeSnapshot(raw)
		if err != nil {
			return nil, false
		}
		lines := pane.SnapshotText(snap)
		// The contract is "bottom line last", and a mostly-empty pane ends in
		// blank rows that carry no information: drop them so the rules see the
		// agent's real last lines.
		for len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		return lines, len(lines) > 0
	}
}

// daemonScreens returns a Manager for reading screens when this process has
// none of its own (`hv -once`, `hv -json`): the running daemon's, if there is
// one. It never starts a daemon — asking what is running must not change what
// is running — and the returned func releases the connection.
func daemonScreens() (session.Manager, func()) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := daemon.Dial(ctx, daemon.ClientOptions{Name: clientName()})
	if err != nil {
		return nil, func() {}
	}
	m := remote.New(c, remote.Options{Name: clientName()})
	return m, func() { _ = m.Close(); _ = c.Close() }
}
