package rank

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// mark sets s aside at base, or fails the test.
func mark(t *testing.T, s fleet.Session, kind AsideKind, d time.Duration) Aside {
	t.Helper()
	a, err := NewAside(s, kind, d, base)
	if err != nil {
		t.Fatalf("NewAside(%s): %v", s.ID, err)
	}
	return a
}

func marks(as ...Aside) map[string]Aside {
	out := map[string]Aside{}
	for _, a := range as {
		out[a.ID] = a
	}
	return out
}

// TestAckSurvivesARescanInTheSameState: an acknowledged waiting agent stays
// set aside on every later scan that reads the same state, however long it
// waits, and the N WAITING count leaves it out.
func TestAckSurvivesARescanInTheSameState(t *testing.T) {
	w := sess("w", fleet.StateNeedsInput, 5*time.Minute)
	other := sess("o", fleet.StateNeedsInput, time.Minute)
	m := marks(mark(t, w, AsideAck, 0))

	for _, later := range []time.Duration{0, 2 * time.Second, time.Hour, 48 * time.Hour} {
		now := base.Add(later)
		got, ended := SetAside(Inbox([]fleet.Session{w, other}, now), m, now)
		if len(ended) != 0 {
			t.Fatalf("+%v: ack ended in the same state: %v", later, ended)
		}
		if want := []string{"o", "w"}; !reflect.DeepEqual(ids(got), want) {
			t.Fatalf("+%v: order = %v, want %v (set aside sorts last)", later, ids(got), want)
		}
		if got[1].Bucket != BucketAside || got[1].Aside == nil {
			t.Fatalf("+%v: acked row is in %q, want %q", later, got[1].Bucket, BucketAside)
		}
		if !strings.HasPrefix(got[1].Why, "seen · ") {
			t.Fatalf("+%v: acked row's reason %q does not say it was seen", later, got[1].Why)
		}
		if !got[1].Waiting() {
			t.Fatalf("+%v: an acked waiting agent must still count as answerable", later)
		}
		c := Counts(got)
		if c[BucketBlocked] != 1 || c[BucketAside] != 1 {
			t.Fatalf("+%v: counts = %v, want 1 waiting and 1 set aside", later, c)
		}
	}
}

// TestAnUnknownReadingKeepsTheMark: a screen nobody could read for one poll is
// not a state change.
func TestAnUnknownReadingKeepsTheMark(t *testing.T) {
	w := sess("w", fleet.StateNeedsInput, time.Minute)
	a := mark(t, w, AsideAck, 0)
	u := w
	u.State = fleet.StateUnknown
	if !a.Holds(u, base.Add(time.Minute)) {
		t.Fatal("an unknown reading ended the ack")
	}
}

// TestAckIsDroppedOnAStateChange: once the state moves, the mark ends and the
// session is ranked as anything else is.
func TestAckIsDroppedOnAStateChange(t *testing.T) {
	w := sess("w", fleet.StateNeedsInput, time.Minute)
	m := marks(mark(t, w, AsideAck, 0))

	working := w
	working.State, working.LastChange = fleet.StateWorking, base.Add(10*time.Second)
	now := base.Add(20 * time.Second)
	got, ended := SetAside(Inbox([]fleet.Session{working}, now), m, now)
	if !reflect.DeepEqual(ended, []string{"w"}) {
		t.Fatalf("ended = %v, want [w]", ended)
	}
	if got[0].Bucket != BucketWorking || got[0].Aside != nil {
		t.Fatalf("after a state change the row is %q (aside %v), want working", got[0].Bucket, got[0].Aside)
	}
}

// TestAckEndsWhenTheStateChangedAndCameBack: the same state again, begun
// after the one that was acknowledged, is a new question.
func TestAckEndsWhenTheStateChangedAndCameBack(t *testing.T) {
	w := sess("w", fleet.StateNeedsInput, time.Minute) // exact: began at base-1m
	a := mark(t, w, AsideAck, 0)
	if !a.Exact {
		t.Fatal("a session with a dated, non-floor LastChange should give an exact mark")
	}
	again := w
	again.LastChange = base.Add(30 * time.Second)
	if a.Holds(again, base.Add(time.Minute)) {
		t.Fatal("the ack survived a new wait that began after it")
	}
	// Two watchers dating the same transition a poll apart is not a change.
	near := w
	near.LastChange = w.LastChange.Add(2 * time.Second)
	if !a.Holds(near, base.Add(time.Minute)) {
		t.Fatal("the ack ended on a re-dating of the same state")
	}
	// A floor time (first seen, not when it began) proves nothing either way.
	floor := again
	floor.ChangeAtLeast = true
	if !a.Holds(floor, base.Add(time.Minute)) {
		t.Fatal("the ack ended on a time that is only when the state was first seen")
	}
}

// TestSnoozeExpires: a snooze holds until its time is up, then the agent
// comes back where it ranks, and a change of state ends it early.
func TestSnoozeExpires(t *testing.T) {
	w := sess("w", fleet.StateNeedsInput, time.Minute)
	a := mark(t, w, AsideSnooze, 15*time.Minute)
	if a.Kind != AsideSnooze || !a.Until.Equal(base.Add(15*time.Minute)) {
		t.Fatalf("snooze = %+v", a)
	}
	m := marks(a)

	now := base.Add(14 * time.Minute)
	got, _ := SetAside(Inbox([]fleet.Session{w}, now), m, now)
	if got[0].Bucket != BucketAside {
		t.Fatalf("at 14m the snooze no longer holds: %q", got[0].Bucket)
	}
	if !strings.HasPrefix(got[0].Why, "snoozed 1m · ") {
		t.Fatalf("snoozed row reason = %q, want it to say how long is left", got[0].Why)
	}

	now = base.Add(15 * time.Minute)
	got, ended := SetAside(Inbox([]fleet.Session{w}, now), m, now)
	if got[0].Bucket != BucketBlocked || !reflect.DeepEqual(ended, []string{"w"}) {
		t.Fatalf("at 15m: bucket %q ended %v, want waiting and [w]", got[0].Bucket, ended)
	}
	if !a.Expired(now) {
		t.Fatal("Expired is false at the snooze's end")
	}

	done := w
	done.State = fleet.StateIdle
	if a.Holds(done, base.Add(time.Minute)) {
		t.Fatal("a state change did not end the snooze early")
	}
	if got := a.Label(base.Add(15*time.Minute - 10*time.Second)); got != "snoozed <1m" {
		t.Fatalf("label under a minute = %q", got)
	}
}

// TestAMarkIsForgottenAfterAWeek bounds the cache file: an agent that went
// away never changes state again.
func TestAMarkIsForgottenAfterAWeek(t *testing.T) {
	a := mark(t, sess("w", fleet.StateNeedsInput, time.Minute), AsideAck, 0)
	if a.Expired(base.Add(6 * 24 * time.Hour)) {
		t.Fatal("an ack expired before a week")
	}
	if !a.Expired(base.Add(8 * 24 * time.Hour)) {
		t.Fatal("an ack outlived a week")
	}
}

// TestAMarkIsNotInheritedByAReusedPID: a process-keyed ID carries the
// process's start time, so a new process with the same pid is a different
// session; and a bare pid, whose start time is unknown, cannot be marked.
func TestAMarkIsNotInheritedByAReusedPID(t *testing.T) {
	t0 := base.Add(-time.Hour)
	old := fleet.QualifyPIDs([]fleet.Session{{ID: fleet.PIDID(42), PID: 42, ProcStart: t0, State: fleet.StateNeedsInput}})[0]
	reused := fleet.QualifyPIDs([]fleet.Session{{ID: fleet.PIDID(42), PID: 42, ProcStart: base, State: fleet.StateNeedsInput}})[0]
	if old.ID == reused.ID {
		t.Fatalf("a reused pid got the same id %q", old.ID)
	}
	m := marks(mark(t, old, AsideAck, 0))
	got, _ := SetAside(Inbox([]fleet.Session{reused}, base), m, base)
	if got[0].Bucket != BucketBlocked {
		t.Fatalf("a new process with a reused pid inherited the old one's ack: %q", got[0].Bucket)
	}

	bare := fleet.Session{ID: fleet.PIDID(42), PID: 42, State: fleet.StateNeedsInput}
	if _, err := NewAside(bare, AsideAck, 0, base); !errors.Is(err, ErrBareProcessID) {
		t.Fatalf("NewAside on a bare pid = %v, want ErrBareProcessID", err)
	}
	unread := fleet.Session{ID: "x", State: fleet.StateUnknown}
	if _, err := NewAside(unread, AsideAck, 0, base); !errors.Is(err, ErrNoState) {
		t.Fatalf("NewAside on an unread state = %v, want ErrNoState", err)
	}
}

// TestSetAsideKeepsOrderWithinTheBucket: set-aside rows keep the order their
// own buckets gave them, waiting first and longest first, then the rest.
func TestSetAsideKeepsOrderWithinTheBucket(t *testing.T) {
	s := []fleet.Session{
		sess("w-short", fleet.StateNeedsInput, time.Minute),
		sess("w-long", fleet.StateNeedsInput, time.Hour),
		sess("idle", fleet.StateIdle, time.Minute),
		sess("run", fleet.StateWorking, time.Minute),
	}
	var as []Aside
	for _, x := range s[:3] {
		as = append(as, mark(t, x, AsideAck, 0))
	}
	got, _ := SetAside(Inbox(s, base), marks(as...), base)
	if want := []string{"run", "w-long", "w-short", "idle"}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("order = %v, want %v", ids(got), want)
	}
	// A mark for a session this scan did not see is neither applied nor ended.
	_, ended := SetAside(Inbox(s[3:], base), marks(as...), base)
	if len(ended) != 0 {
		t.Fatalf("marks for sessions missing from one scan were ended: %v", ended)
	}
}
