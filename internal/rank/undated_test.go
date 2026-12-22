package rank

import (
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// TestNoDurationIsClaimedForAStateNobodySawBegin: the Console called a job
// that ended days ago "finished 2s ago" (counted from its own first scan), and
// `hv -once` called a turn that had just begun "working 47h" (counted from the
// session's start).
func TestNoDurationIsClaimedForAStateNobodySawBegin(t *testing.T) {
	now := t0.Add(113 * time.Hour)
	for st, want := range map[fleet.State]string{
		fleet.StateDone:         "finished · started 113h ago",
		fleet.StateWorking:      "working · started 113h ago",
		fleet.StateIdle:         "idle · started 113h ago",
		fleet.StateNeedsInput:   "waiting for input · started 113h ago",
		fleet.StateLimitReached: "rate limited · started 113h ago",
	} {
		s := fleet.Session{ID: "a", State: st, StartedAt: t0}
		if got := Inbox([]fleet.Session{s}, now)[0].Why; got != want {
			t.Errorf("one-shot scan: %q, want %q", got, want)
		}
		stamped := NewTracker().Stamp([]fleet.Session{s}, now)
		if got := Inbox(stamped, now.Add(2*time.Second))[0].Why; got != want {
			t.Errorf("first Console scan: %q, want %q", got, want)
		}
	}
	if got := Inbox([]fleet.Session{{ID: "a", State: fleet.StateWorking}}, now)[0].Why; got != "working" {
		t.Errorf("no times at all: %q", got)
	}
}

func TestTrackerMarksOnlyAFirstSightAsALowerBound(t *testing.T) {
	tr := NewTracker()
	see := func(st fleet.State, sec int, src time.Time) bool {
		s := tsess("a", st)
		s.LastChange = src
		return tr.Stamp([]fleet.Session{s}, at(sec))[0].ChangeAtLeast
	}
	if !see(fleet.StateWorking, 0, time.Time{}) || !see(fleet.StateWorking, 2, time.Time{}) {
		t.Fatal("a state already there at first sight is a lower bound for as long as it lasts")
	}
	if see(fleet.StateIdle, 4, time.Time{}) || see(fleet.StateIdle, 6, time.Time{}) {
		t.Fatal("a transition the Tracker saw is exact")
	}
	if NewTracker().Stamp([]fleet.Session{{ID: "b", State: fleet.StateIdle, LastChange: at(-9)}}, at(0))[0].ChangeAtLeast {
		t.Fatal("a source that dated the state is exact")
	}
}
