// Package rank turns a fleet into the Inbox: an ordered answer to "what is waiting
// on me?". It is pure — no I/O, no clock reads beyond the now it is handed — so it
// is table-testable, which is the point.
package rank

import (
	"sort"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// Bucket is the coarse grouping shown as a section header. Order is significance
// order, and it is the whole opinion of this package.
type Bucket string

const (
	BucketBlocked Bucket = "waiting on you" // needs_input, limit_reached
	BucketDone    Bucket = "finished"       // idle, done — ready for a new task
	BucketWorking Bucket = "working"        // leave them alone
	BucketUnknown Bucket = "unknown"        // state could not be read
	// BucketAside (aside.go) is last: acknowledged and snoozed sessions.
)

// Item is one ranked row.
type Item struct {
	Session fleet.Session
	Bucket  Bucket
	Score   int    // higher sorts first within a bucket
	Why     string // one short line for the UI; never empty
	// Aside is the mark that put this row in BucketAside (see SetAside); nil
	// for every other row.
	Aside *Aside
}

// Inbox ranks a fleet. Contract the implementation must honour:
//
//   - Bucket order is always Blocked, Done, Working, Unknown. A working agent must
//     never outrank a blocked one, however long it has run.
//   - Within Blocked, longer-waiting first — that is the cost being paid.
//   - Within Done, most recently finished first.
//   - Within Working, longest in that state first.
//   - "How long" is measured from Session.LastChange — when the session entered
//     its state, stamped by a hook or by a Tracker on the transition — and
//     falls back to StartedAt only when nothing knows.
//   - The order must be total and deterministic: ties break on ID so the list never
//     flickers between two-second polls. This is a correctness requirement, not
//     polish; a jittering list is unusable for selection.
//   - Why is always populated, drawn from Session.StateReason when there is one.
func Inbox(sessions []fleet.Session, now time.Time) []Item {
	if len(sessions) == 0 {
		return nil
	}
	items := make([]Item, 0, len(sessions))
	for _, s := range sessions {
		b := BucketFor(s.State)
		st := stamp(s)
		age := elapsed(st, now)

		items = append(items, Item{
			Session: s,
			Bucket:  b,
			Score:   scoreFor(b, st, age),
			Why:     why(s, age, now),
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		// Pointers, not copies: an Item carries a whole fleet.Session, and
		// copying two per comparison was most of the sort's cost.
		a, b := &items[i], &items[j]
		if oa, ob := bucketOrder[a.Bucket], bucketOrder[b.Bucket]; oa != ob {
			return oa < ob
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		// Total order: never let two rows compare equal, or the list flickers
		// between polls.
		return a.Session.ID < b.Session.ID
	})
	return items
}

// Counts summarises a ranked list for the status bar, e.g. "2 waiting · 1 finished · 4 working".
func Counts(items []Item) map[Bucket]int {
	out := make(map[Bucket]int, 4)
	for _, it := range items {
		out[it.Bucket]++
	}
	return out
}
