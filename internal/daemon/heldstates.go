package daemon

import (
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
)

// Time in state, held by the daemon.
//
// How long an agent has been waiting is only knowable by something that saw
// it start waiting, and a Console only sees what happens while it is open: a
// new Console used to start every clock at zero. The daemon outlives every
// Console and already reads its agents every few seconds (the notifier in
// cmd/hv), so it is the one that remembers when each pane entered its state,
// and session.list hands that to whoever asks (PaneInfo.HeldState/HeldSince).
//
// It is memory, not state on disk: a restarted daemon starts its clocks again
// from the moment it first reads each pane, which is the honest lower bound
// (rank.Tracker's rules, applied here exactly as the Console applies them).

// heldFresh is how old the watcher's last reading may be and still be handed
// out. Past it the watcher has stopped reading (a stuck list, a daemon with
// no watcher), and an old "waiting since" for a state that has changed and
// changed back would be a wrong answer, not a stale one.
const heldFresh = 10 * time.Second

// PaneStateReading is one reading of a pane's agent state, for
// [Server.RecordPaneStates].
type PaneStateReading struct {
	SessionID string
	PaneID    string
	State     fleet.State
	// At is when the state began, when the reader knows it (a hook's event
	// time); zero when it does not (a screen reading).
	At time.Time
}

type heldState struct {
	state fleet.State
	since time.Time
}

type heldStates struct {
	mu sync.Mutex
	tr *rank.Tracker
	at time.Time            // when the last reading was recorded
	m  map[string]heldState // by heldKey
}

func heldKey(sessionID, paneID string) string { return sessionID + "\x00" + paneID }

// RecordPaneStates records one reading of every pane the caller watches, taken
// at now. A pane missing from it is no longer handed out (its clock is kept
// for a while, as rank.Tracker keeps one, in case the next reading has it
// again). An unknown state is not a transition and hands nothing out for
// that pane. Safe for concurrent use.
func (s *Server) RecordPaneStates(readings []PaneStateReading, now time.Time) {
	if s == nil {
		return
	}
	sessions := make([]fleet.Session, 0, len(readings))
	for _, r := range readings {
		if r.SessionID == "" || r.PaneID == "" {
			continue
		}
		sessions = append(sessions, fleet.Session{ID: heldKey(r.SessionID, r.PaneID), State: r.State, LastChange: r.At})
	}
	h := &s.held
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tr == nil {
		h.tr = rank.NewTracker()
	}
	m := make(map[string]heldState, len(sessions))
	for _, x := range h.tr.Stamp(sessions, now) {
		if x.State == "" || x.State == fleet.StateUnknown || x.LastChange.IsZero() {
			continue
		}
		m[x.ID] = heldState{state: x.State, since: x.LastChange}
	}
	h.m, h.at = m, now
}

// heldState is what the watcher holds for one pane, if its last reading is
// fresh as of now.
func (s *Server) heldState(sessionID, paneID string, now time.Time) (heldState, bool) {
	if s == nil {
		return heldState{}, false
	}
	h := &s.held
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.m == nil || now.Sub(h.at) > heldFresh {
		return heldState{}, false
	}
	v, ok := h.m[heldKey(sessionID, paneID)]
	return v, ok
}

// fillHeld sets HeldState/HeldSince on every pane the watcher holds.
func (s *Server) fillHeld(infos []SessionInfo, now time.Time) {
	for i := range infos {
		for j := range infos[i].Panes {
			p := &infos[i].Panes[j]
			if v, ok := s.heldState(infos[i].ID, p.ID, now); ok {
				p.HeldState, p.HeldSince = v.state, v.since
			}
		}
	}
}
