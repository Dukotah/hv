package rank

import (
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// Held is what a longer-lived watcher has seen of one process's agent: the
// state it last read and when the agent entered that state. hv's daemon is
// that watcher for the panes it runs; it outlives every Console, so it can
// still say "waiting since 10:02" to a Console opened at 10:12.
type Held struct {
	State fleet.State
	Since time.Time
}

// Recall dates sessions from what a watcher holds, keyed by PID, so a Tracker
// that has never seen a session can start its clock from when the session
// really entered its state rather than from now. Run it BEFORE Tracker.Stamp:
// it only fills in the source time Stamp already uses on first sight.
//
// A held time is used only when the watcher read the SAME state this scan
// did: a watcher that saw "working" says nothing about how long the session
// has been waiting. When a source already dated the state (a hook's event
// time), the earlier of the two wins, because both claim when the same state
// began and the earlier one saw it begin. A session with no PID, or a PID the
// watcher does not hold, is left as it was. sessions is modified in place and
// returned.
func Recall(sessions []fleet.Session, held map[int]Held) []fleet.Session {
	if len(held) == 0 {
		return sessions
	}
	for i := range sessions {
		s := &sessions[i]
		if s.PID <= 0 || s.State == "" || s.State == fleet.StateUnknown {
			continue
		}
		h, ok := held[s.PID]
		if !ok || h.State != s.State || h.Since.IsZero() {
			continue
		}
		if s.LastChange.IsZero() || h.Since.Before(s.LastChange) {
			s.LastChange = h.Since
		}
	}
	return sessions
}
