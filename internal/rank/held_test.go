package rank

import (
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
)

func withPID(s fleet.Session, pid int) fleet.Session { s.PID = pid; return s }

// TestRecallStartsATrackerFromTheWatchersClock: a Tracker that has never seen
// a session (a Console just opened) dates it from the watcher's time, not now.
func TestRecallStartsATrackerFromTheWatchersClock(t *testing.T) {
	held := map[int]Held{7: {State: fleet.StateNeedsInput, Since: at(-600)}}
	tr := NewTracker()
	s := Recall([]fleet.Session{withPID(tsess("a", fleet.StateNeedsInput), 7)}, held)
	if got := tr.Stamp(s, at(0))[0].LastChange; !got.Equal(at(-600)) {
		t.Fatalf("first sight = %v, want the watcher's %v", got, at(-600))
	}
	// Later scans keep it, held or not.
	if got := stamp1(tr, withPID(tsess("a", fleet.StateNeedsInput), 7), at(2)); !got.Equal(at(-600)) {
		t.Fatalf("next scan = %v, want it kept", got)
	}
}

func TestRecallRules(t *testing.T) {
	held := map[int]Held{
		1: {State: fleet.StateNeedsInput, Since: at(-600)},
		2: {State: fleet.StateWorking, Since: at(-600)},
		3: {State: fleet.StateNeedsInput},
	}
	hooked := withPID(tsess("hooked-late", fleet.StateNeedsInput), 1)
	hooked.LastChange = at(-60)
	hookedEarly := withPID(tsess("hooked-early", fleet.StateNeedsInput), 1)
	hookedEarly.LastChange = at(-900)
	cases := []struct {
		name string
		in   fleet.Session
		want int // seconds from t0; 1 means "left zero"
	}{
		{"same state", withPID(tsess("a", fleet.StateNeedsInput), 1), -600},
		{"different state says nothing", withPID(tsess("b", fleet.StateNeedsInput), 2), 1},
		{"no time held", withPID(tsess("c", fleet.StateNeedsInput), 3), 1},
		{"pid not held", withPID(tsess("d", fleet.StateNeedsInput), 4), 1},
		{"no pid", tsess("e", fleet.StateNeedsInput), 1},
		{"unknown is not a state", withPID(tsess("f", fleet.StateUnknown), 1), 1},
		{"earlier than a hook's time wins", hooked, -600},
		{"a hook's earlier time is kept", hookedEarly, -900},
	}
	for _, c := range cases {
		got := Recall([]fleet.Session{c.in}, held)[0].LastChange
		if c.want == 1 {
			if !got.IsZero() {
				t.Errorf("%s: LastChange = %v, want untouched (zero)", c.name, got)
			}
			continue
		}
		if !got.Equal(at(c.want)) {
			t.Errorf("%s: LastChange = %v, want %v", c.name, got, at(c.want))
		}
	}
}
