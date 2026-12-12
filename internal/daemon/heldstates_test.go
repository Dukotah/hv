package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// TestRecordPaneStatesHoldsWhenEachPaneEnteredItsState: the daemon keeps a
// pane's clock running across readings in the same state, restarts it on a
// transition, keeps it through an unreadable reading, and hands out nothing
// once its watcher has stopped reading.
func TestRecordPaneStatesHoldsWhenEachPaneEnteredItsState(t *testing.T) {
	var s Server
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	read := func(st fleet.State, sec int) {
		s.RecordPaneStates([]PaneStateReading{{SessionID: "s1", PaneID: "p1", State: st}}, t0.Add(time.Duration(sec)*time.Second))
	}
	held := func(sec int) (heldState, bool) {
		return s.heldState("s1", "p1", t0.Add(time.Duration(sec)*time.Second))
	}

	if _, ok := held(0); ok {
		t.Fatal("a daemon that never read anything holds a state")
	}
	read(fleet.StateNeedsInput, 0)
	read(fleet.StateNeedsInput, 2)
	read(fleet.StateNeedsInput, 600)
	if v, ok := held(600); !ok || v.state != fleet.StateNeedsInput || !v.since.Equal(t0) {
		t.Fatalf("after ten minutes waiting: %+v, %v; want needs_input since t0", v, ok)
	}
	read(fleet.StateUnknown, 602) // a screen that could not be read
	if _, ok := held(602); ok {
		t.Fatal("an unknown reading handed out a state")
	}
	read(fleet.StateNeedsInput, 604)
	if v, ok := held(604); !ok || !v.since.Equal(t0) {
		t.Fatalf("an unknown reading restarted the clock: %+v", v)
	}
	read(fleet.StateWorking, 606)
	if v, ok := held(606); !ok || v.state != fleet.StateWorking || !v.since.Equal(t0.Add(606*time.Second)) {
		t.Fatalf("a transition: %+v; want working since the reading that saw it", v)
	}
	if _, ok := held(606 + int(heldFresh/time.Second) + 1); ok {
		t.Fatal("a reading older than heldFresh was handed out")
	}
	if _, ok := s.heldState("s1", "other", t0.Add(606*time.Second)); ok {
		t.Fatal("a pane never read holds a state")
	}

	// A hook's event time dates the state on first sight.
	hookAt := t0.Add(-time.Hour)
	s.RecordPaneStates([]PaneStateReading{{SessionID: "s2", PaneID: "p1", State: fleet.StateIdle, At: hookAt}}, t0)
	if v, ok := s.heldState("s2", "p1", t0); !ok || !v.since.Equal(hookAt) {
		t.Fatalf("hook-dated reading: %+v, %v; want since %v", v, ok, hookAt)
	}
	// s1 was not in that reading: it is no longer handed out.
	if _, ok := s.heldState("s1", "p1", t0); ok {
		t.Fatal("a pane missing from the last reading is still handed out")
	}
}

func TestFillHeldSetsOnlyHeldPanes(t *testing.T) {
	var s Server
	now := time.Now()
	s.RecordPaneStates([]PaneStateReading{{SessionID: "s1", PaneID: "p1", State: fleet.StateNeedsInput}}, now)
	infos := []SessionInfo{{ID: "s1", Panes: []PaneInfo{{ID: "p1"}, {ID: "p2"}}}}
	s.fillHeld(infos, now)
	if p := infos[0].Panes[0]; p.HeldState != fleet.StateNeedsInput || !p.HeldSince.Equal(now) {
		t.Fatalf("held pane: %+v", p)
	}
	if p := infos[0].Panes[1]; p.HeldState != "" || !p.HeldSince.IsZero() {
		t.Fatalf("a pane the watcher did not read: %+v", p)
	}
}

// TestHeldStateIsAdditive: an old client decodes a new daemon's pane, a new
// client reads an old daemon's pane as "not known", and a pane with nothing
// held does not send the fields at all.
func TestHeldStateIsAdditive(t *testing.T) {
	since := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	b, err := json.Marshal(PaneInfo{ID: "p1", PID: 9, ExitCode: -1, HeldState: fleet.StateNeedsInput, HeldSince: since})
	if err != nil {
		t.Fatal(err)
	}
	var old oldPaneInfo
	if err := json.Unmarshal(b, &old); err != nil || old.PID != 9 {
		t.Fatalf("an old client cannot read a new daemon's pane: %+v, %v (%s)", old, err, b)
	}
	var round PaneInfo
	if err := json.Unmarshal(b, &round); err != nil || round.HeldState != fleet.StateNeedsInput || !round.HeldSince.Equal(since) {
		t.Fatalf("round trip: %+v, %v", round, err)
	}

	b, _ = json.Marshal(oldPaneInfo{ID: "p1", PID: 9})
	var neu PaneInfo
	if err := json.Unmarshal(b, &neu); err != nil || neu.HeldState != "" || !neu.HeldSince.IsZero() {
		t.Fatalf("a new client misreads an old daemon's pane: %+v, %v", neu, err)
	}

	b, _ = json.Marshal(PaneInfo{ID: "p1", ExitCode: -1})
	if strings.Contains(string(b), "held") {
		t.Fatalf("a pane with nothing held carries the fields: %s", b)
	}
}
