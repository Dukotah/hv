package rank

import (
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

var t0 = time.Unix(1_700_000_000, 0)

func at(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }

func tsess(id string, st fleet.State) fleet.Session {
	return fleet.Session{ID: id, State: st, StateReason: "test", StartedAt: t0.Add(-24 * time.Hour)}
}

func stamp1(tr *Tracker, s fleet.Session, now time.Time) time.Time {
	return tr.Stamp([]fleet.Session{s}, now)[0].LastChange
}

func TestTrackerStampsOnTransitionOnly(t *testing.T) {
	tr := NewTracker()
	if got := stamp1(tr, tsess("a", fleet.StateWorking), at(0)); !got.Equal(at(0)) {
		t.Fatalf("first sight = %v, want now", got)
	}
	// Same state on later scans: the clock keeps running, it is not re-stamped.
	for _, sec := range []int{2, 4, 6} {
		if got := stamp1(tr, tsess("a", fleet.StateWorking), at(sec)); !got.Equal(at(0)) {
			t.Fatalf("scan at %ds re-stamped a session whose state did not change: %v", sec, got)
		}
	}
	if got := stamp1(tr, tsess("a", fleet.StateNeedsInput), at(8)); !got.Equal(at(8)) {
		t.Fatalf("transition = %v, want the scan that saw it", got)
	}
	if got := stamp1(tr, tsess("a", fleet.StateNeedsInput), at(60)); !got.Equal(at(8)) {
		t.Fatalf("after the transition = %v, want it kept", got)
	}
}

func TestTrackerPrefersTheHookTimeOnATransition(t *testing.T) {
	tr := NewTracker()
	stamp1(tr, tsess("a", fleet.StateWorking), at(0))

	// The hook fired at 5s; this scan only noticed at 7s.
	s := tsess("a", fleet.StateNeedsInput)
	s.LastChange = at(5)
	if got := stamp1(tr, s, at(7)); !got.Equal(at(5)) {
		t.Fatalf("transition with a hook time = %v, want the hook's 5s", got)
	}

	// A hook time from BEFORE the previous state began cannot be this
	// transition's: it is a stale report, so the scan's own time is used.
	s = tsess("a", fleet.StateIdle)
	s.LastChange = at(1)
	if got := stamp1(tr, s, at(9)); !got.Equal(at(9)) {
		t.Fatalf("transition with a stale hook time = %v, want now", got)
	}
}

func TestTrackerFirstSightUsesTheHookTime(t *testing.T) {
	tr := NewTracker()
	s := tsess("a", fleet.StateNeedsInput)
	s.LastChange = at(-600)
	if got := stamp1(tr, s, at(0)); !got.Equal(at(-600)) {
		t.Fatalf("first sight with a hook time = %v, want the hook's", got)
	}
	// A clock ahead of ours is clamped, never a negative age.
	s = tsess("b", fleet.StateNeedsInput)
	s.LastChange = at(3600)
	if got := stamp1(tr, s, at(0)); !got.Equal(at(0)) {
		t.Fatalf("future hook time = %v, want clamped to now", got)
	}
}

func TestTrackerUnknownIsNotATransition(t *testing.T) {
	tr := NewTracker()
	stamp1(tr, tsess("a", fleet.StateNeedsInput), at(0))
	stamp1(tr, tsess("a", fleet.StateUnknown), at(2)) // the screen could not be read once
	if got := stamp1(tr, tsess("a", fleet.StateNeedsInput), at(4)); !got.Equal(at(0)) {
		t.Fatalf("an unknown poll restarted the clock: %v", got)
	}
}

func TestTrackerForgetsSessionsLongGone(t *testing.T) {
	tr := NewTracker()
	stamp1(tr, tsess("a", fleet.StateNeedsInput), at(0))
	// A miss shorter than the forget window keeps the clock.
	tr.Stamp(nil, at(60))
	if got := stamp1(tr, tsess("a", fleet.StateNeedsInput), at(120)); !got.Equal(at(0)) {
		t.Fatalf("a short miss restarted the clock: %v", got)
	}
	tr.Stamp(nil, at(120).Add(trackerForget+time.Second))
	if _, ok := tr.seen["a"]; ok {
		t.Fatal("a session gone past the forget window is still remembered")
	}
}

// TestWaitingLongestFirst is issue #10's acceptance: within "waiting on you",
// the agent that has waited longest is first — by when it STARTED waiting, not
// when its process started.
func TestWaitingLongestFirst(t *testing.T) {
	tr := NewTracker()
	older := tsess("z-waited-longest", fleet.StateWorking)
	older.StartedAt = at(-60) // started recently...
	newer := tsess("a-waited-less", fleet.StateWorking)
	newer.StartedAt = at(-86400) // ...this one a day ago

	tr.Stamp([]fleet.Session{older, newer}, at(0))
	older.State, newer.State = fleet.StateNeedsInput, fleet.StateWorking
	tr.Stamp([]fleet.Session{older, newer}, at(10)) // z starts waiting at 10s
	older.State, newer.State = fleet.StateNeedsInput, fleet.StateNeedsInput
	tr.Stamp([]fleet.Session{older, newer}, at(20)) // a starts waiting at 20s

	stamped := tr.Stamp([]fleet.Session{newer, older}, at(30))
	items := Inbox(stamped, at(30))
	if len(items) != 2 || items[0].Session.ID != "z-waited-longest" {
		ids := []string{}
		for _, it := range items {
			ids = append(ids, it.Session.ID)
		}
		t.Fatalf("order = %v, want the one waiting since 10s first", ids)
	}
	if items[0].Bucket != BucketBlocked || items[1].Bucket != BucketBlocked {
		t.Fatalf("buckets = %v, %v", items[0].Bucket, items[1].Bucket)
	}
	// And the same for working: longest in the state first.
	w1, w2 := tsess("w-new", fleet.StateWorking), tsess("w-old", fleet.StateWorking)
	tr2 := NewTracker()
	tr2.Stamp([]fleet.Session{w2}, at(0))
	stamped = tr2.Stamp([]fleet.Session{w1, w2}, at(50))
	items = Inbox(stamped, at(60))
	if items[0].Session.ID != "w-old" {
		t.Fatalf("working order = %s first, want w-old", items[0].Session.ID)
	}
}

func TestNilTrackerIsANoOp(t *testing.T) {
	var tr *Tracker
	in := []fleet.Session{tsess("a", fleet.StateWorking)}
	if got := tr.Stamp(in, at(0)); !got[0].LastChange.IsZero() {
		t.Fatalf("nil tracker stamped %v", got[0].LastChange)
	}
}
