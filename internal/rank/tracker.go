package rank

import (
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// Tracker stamps Session.LastChange: when each session entered the state it is
// in now. It is the scan loop's memory between polls, which is the only place
// a transition can be seen — no source reports one, except hooks, which report
// their own event time.
//
// It persists nothing. A Tracker that has never seen a session cannot know
// how long it has been in its state, and says the honest lower bound: since
// it first saw it (or since the hook says, when a hook decided the state, or
// since hv's daemon says, when Recall ran first: see held.go).
//
// Inbox stays pure: a Tracker runs BEFORE it, over the merged fleet, and Inbox
// only reads the stamps.
type Tracker struct {
	mu   sync.Mutex
	seen map[string]trackEntry
}

type trackEntry struct {
	state fleet.State
	since time.Time // when state began
	floor bool      // since is only when the state was first SEEN
	last  time.Time // when the session was last in a scan
}

// trackerForget is how long a session missing from scans is remembered. A
// scan that misses a session (a source timed out) must not reset its clock,
// but a session gone for good must not be remembered for ever either.
const trackerForget = 10 * time.Minute

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker { return &Tracker{seen: map[string]trackEntry{}} }

// Stamp sets each session's LastChange from what this Tracker has seen, and
// remembers this scan. sessions is modified in place and returned. Safe for
// concurrent use; scans are expected in time order.
//
// The rules, per session (keyed by ID):
//
//   - An unknown state is the absence of information, not a transition: the
//     session keeps the clock of the last real state it was seen in, so a
//     screen that could not be read for one poll does not restart "waiting
//     12m" at zero.
//   - First sight: the hook's time when a hook reported the state (that is the
//     moment it began), otherwise now, marked ChangeAtLeast: the state was
//     already there, so now is a lower bound and not when it began.
//   - Same state as last scan: the clock keeps running from when it began.
//   - A transition: now — or the hook's own time when it is later than the
//     previous state's start, because the hook fired ON the transition, up to
//     a poll interval before this scan noticed it.
//
// A source time in the future (another machine's clock) is clamped to now.
func (t *Tracker) Stamp(sessions []fleet.Session, now time.Time) []fleet.Session {
	if t == nil {
		return sessions
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seen == nil {
		t.seen = map[string]trackEntry{}
	}
	for i := range sessions {
		s := &sessions[i]
		if s.ID == "" {
			continue
		}
		src := s.LastChange
		if src.After(now) {
			src = now
		}
		prev, known := t.seen[s.ID]
		if s.State == "" || s.State == fleet.StateUnknown {
			if known {
				prev.last = now
				t.seen[s.ID] = prev
			}
			continue
		}
		var (
			since time.Time
			floor bool
		)
		switch {
		case !known:
			since, floor = now, src.IsZero()
			if !src.IsZero() {
				since = src
			}
		case prev.state == s.State:
			since, floor = prev.since, prev.floor
		default:
			since = now
			if !src.IsZero() && src.After(prev.since) {
				since = src
			}
		}
		s.LastChange, s.ChangeAtLeast = since, floor
		t.seen[s.ID] = trackEntry{state: s.State, since: since, floor: floor, last: now}
	}
	for id, e := range t.seen {
		if now.Sub(e.last) > trackerForget {
			delete(t.seen, id)
		}
	}
	return sessions
}
