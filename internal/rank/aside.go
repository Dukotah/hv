package rank

import (
	"errors"
	"sort"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// Ack and snooze: setting an agent aside.
//
// An agent waiting on you stays at the top of the Inbox until it is answered.
// Sometimes you have seen it and want it out of the way for now. An Aside is
// that decision about one session: it moves the session's row out of its
// bucket into BucketAside, at the bottom of the Inbox, where it is still
// listed and still says what it is doing, and the `N WAITING` count no longer
// counts it.
//
// It lasts until the session's state changes, and a snooze also until its
// time is up. "Changes" is decided by Holds, the one rule both the Console and
// the daemon's notifier apply.
//
// The identity is fleet.Session.ID, never a row index or a bare pid: a
// process-keyed ID carries the process's start time (fleet.QualifyPIDs), so a
// reused pid is a different ID and cannot inherit an old mark. A bare
// "pid:<n>" (start time unknown) is refused by NewAside for that reason.

// AsideKind says how a session was set aside.
type AsideKind string

const (
	// AsideAck: seen; out of the way until its state changes.
	AsideAck AsideKind = "ack"
	// AsideSnooze: out of the way until Until, or until its state changes.
	AsideSnooze AsideKind = "snooze"
)

// BucketAside holds the sessions set aside. It sorts after every other bucket,
// and it is a bucket of its own rather than a flag on a row so that every
// count of "waiting on you" (the section header, the badge, the tab strip,
// `hv -json`) leaves them out without each having to remember to.
const BucketAside Bucket = "set aside"

// Aside is one session set aside. Its JSON shape is the cache file's
// (internal/aside).
type Aside struct {
	// ID is the fleet session's ID.
	ID string `json:"id"`
	// Session and PID name the hv session and the process, when hv runs the
	// agent, so the daemon's notifier (which knows agents by session) can
	// apply the mark too. Both are empty for an agent hv does not run.
	Session string `json:"session,omitempty"`
	PID     int    `json:"pid,omitempty"`

	Kind AsideKind `json:"kind"`
	// State is the state the session was in when it was set aside, and
	// Since when it entered that state, if anything knew. Exact says Since is
	// when the state began rather than only when it was first seen.
	State fleet.State `json:"state"`
	Since time.Time   `json:"since,omitzero"`
	Exact bool        `json:"exact,omitempty"`
	// At is when it was set aside; Until when a snooze ends (zero for an ack).
	At    time.Time `json:"at"`
	Until time.Time `json:"until,omitzero"`
}

// asideSlack is how far two readings of when the same state began may differ
// and still be the same state. Different watchers date one transition from
// different evidence (a hook's event time, the daemon's poll, the Console's),
// up to a poll interval or two apart. A state that ended and began again
// inside this window is read as unchanged, which costs at most one missed
// return to the top of the Inbox.
const asideSlack = 5 * time.Second

// asideForget is how long a mark is kept at all. A session that went away
// never changes state again, so without a bound its mark would stay in the
// cache file for ever.
const asideForget = 7 * 24 * time.Hour

// Errors from NewAside.
var (
	// ErrBareProcessID: the session is known only by a pid whose start time
	// could not be read, so the mark could be inherited by a reused pid.
	ErrBareProcessID = errors.New("its process start time is unknown, so a later process with the same pid could inherit the mark")
	// ErrNoState: the session's state could not be read, so there is no state
	// whose change would end the mark.
	ErrNoState = errors.New("its state is unknown, so there is no change to wait for")
)

// NewAside sets s aside at now. For a snooze, d is how long; d <= 0 makes it
// an ack (until the state changes).
func NewAside(s fleet.Session, kind AsideKind, d time.Duration, now time.Time) (Aside, error) {
	if _, q, ok := fleet.ParsePIDID(s.ID); ok && q == "" {
		return Aside{}, ErrBareProcessID
	}
	if s.ID == "" || s.State == "" || s.State == fleet.StateUnknown {
		return Aside{}, ErrNoState
	}
	a := Aside{ID: s.ID, PID: s.PID, Kind: AsideAck, State: s.State, At: now}
	if !s.LastChange.IsZero() {
		a.Since, a.Exact = s.LastChange, !s.ChangeAtLeast
	}
	if kind == AsideSnooze && d > 0 {
		a.Kind, a.Until = AsideSnooze, now.Add(d)
	}
	return a, nil
}

// Holds reports whether a still applies to s, as read at now. s must be the
// session a names (the caller matched them by ID).
//
//   - A snooze whose time is up does not hold.
//   - An unknown reading holds: a screen nobody could read for one poll says
//     nothing about whether the agent moved (the Tracker's rule).
//   - Any other state than the one it was set aside in does not hold.
//   - The same state does not hold when both times are exact and the
//     session's began after the mark's: it changed and came back, which is
//     news (a new question, not the one you saw).
func (a Aside) Holds(s fleet.Session, now time.Time) bool {
	if a.Expired(now) {
		return false
	}
	if s.State == "" || s.State == fleet.StateUnknown {
		return true
	}
	if s.State != a.State {
		return false
	}
	if a.Exact && !a.Since.IsZero() && !s.LastChange.IsZero() && !s.ChangeAtLeast &&
		s.LastChange.Sub(a.Since) > asideSlack {
		return false
	}
	return true
}

// Expired reports whether a snooze's time is up, or the mark is too old to
// keep at all.
func (a Aside) Expired(now time.Time) bool {
	if a.Kind == AsideSnooze && !a.Until.IsZero() && !now.Before(a.Until) {
		return true
	}
	return !a.At.IsZero() && now.Sub(a.At) > asideForget
}

// Label is the mark as a row shows it: "seen", or "snoozed 12m" (time left).
func (a Aside) Label(now time.Time) string {
	if a.Kind == AsideSnooze && !a.Until.IsZero() {
		left := a.Until.Sub(now)
		if left < time.Minute {
			// Never "snoozed 0s": under a minute is rounded up, so the label
			// does not claim it is already over.
			return "snoozed <1m"
		}
		return "snoozed " + humanDur(left)
	}
	return "seen"
}

// Waiting reports whether the item's session is waiting on the user, set
// aside or not: an acknowledged question can still be answered.
func (it Item) Waiting() bool { return BucketFor(it.Session.State) == BucketBlocked }

// SetAside moves every item with a mark that holds into BucketAside and
// re-sorts the list, and returns which marks no longer hold (for the caller
// to drop). A mark for a session not in items is neither applied nor
// reported: a session one scan missed has not changed state.
//
// The moved item keeps its Session and Score; its Why is prefixed with the
// mark's label, so the row says both that it was set aside and what it is
// doing. Within BucketAside the rows keep the order their own buckets gave
// them (waiting first, longest first), then by ID.
func SetAside(items []Item, marks map[string]Aside, now time.Time) (out []Item, ended []string) {
	if len(marks) == 0 || len(items) == 0 {
		return items, nil
	}
	out = make([]Item, len(items))
	copy(out, items)
	from := make(map[string]Bucket, len(marks))
	for i := range out {
		it := &out[i]
		a, ok := marks[it.Session.ID]
		if !ok {
			continue
		}
		if !a.Holds(it.Session, now) {
			ended = append(ended, a.ID)
			continue
		}
		from[it.Session.ID] = it.Bucket
		it.Bucket = BucketAside
		it.Why = a.Label(now) + " · " + it.Why
		mark := a
		it.Aside = &mark
	}
	if len(from) == 0 {
		return out, ended
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if oa, ob := bucketOrder[a.Bucket], bucketOrder[b.Bucket]; oa != ob {
			return oa < ob
		}
		if a.Bucket == BucketAside {
			if fa, fb := bucketOrder[from[a.Session.ID]], bucketOrder[from[b.Session.ID]]; fa != fb {
				return fa < fb
			}
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.Session.ID < b.Session.ID
	})
	sort.Strings(ended)
	return out, ended
}
