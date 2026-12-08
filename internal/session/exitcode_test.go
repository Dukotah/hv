package session

import (
	"errors"
	"testing"
	"time"
)

// mustCreate makes a one-pane session, which is what every test here needs.
func mustCreate(t *testing.T, m *Mux) Info {
	t.Helper()
	info, err := m.Create(t.Context(), CreateSpec{
		Name: "exits", Cols: 80, Rows: 24, First: &PaneSpec{Command: []string{"agent"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(info.Panes) != 1 {
		t.Fatalf("Create made %d panes; want 1", len(info.Panes))
	}
	return info
}

// A pane that is still running must report -1, not 0.
//
// Zero means "exited cleanly". A live agent whose pane reports 0 reads as a
// finished one, and the whole point of carrying a status is to tell a crash from
// a clean finish — a default that says "clean finish" about a working process is
// the one wrong answer. Fails on any implementation that leaves the field at its
// Go zero value until death.
func TestALivePaneReportsAnUnknownExitCodeNotSuccess(t *testing.T) {
	m, _ := newFakeMux(t)
	info := mustCreate(t, m)
	p := info.Panes[0]
	if p.Exited {
		t.Fatal("a freshly created pane is already exited")
	}
	if p.ExitCode != -1 {
		t.Fatalf("live pane ExitCode = %d; want -1 (unknown)", p.ExitCode)
	}
}

// A pane that dies must report the status, and it must reach a subscriber on the
// exit event — not only the next List. A client that has to poll to learn an
// agent crashed will show a dead pane as working until its next refresh.
func TestAnExitedPaneReportsItsStatusOnTheEventAndInInfo(t *testing.T) {
	m, runners := newFakeMux(t)
	info := mustCreate(t, m)
	events, cancel, err := m.Subscribe(t.Context(), info.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()

	runners.at(0).exitWith(7, errors.New("exit status 7"))

	deadline := time.After(5 * time.Second)
	var got Event
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event stream closed before the exit arrived")
			}
			if ev.Kind != EventPaneExit {
				continue
			}
			got = ev
		case <-deadline:
			t.Fatal("no pane.exit event within 5s")
		}
		break
	}
	if got.ExitCode != 7 {
		t.Fatalf("exit event ExitCode = %d; want 7", got.ExitCode)
	}
	if got.ExitErr == "" {
		t.Fatal("exit event carries a code but no human reason; both are needed")
	}

	after, err := m.Get(t.Context(), info.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !after.Panes[0].Exited || after.Panes[0].ExitCode != 7 {
		t.Fatalf("after exit: Exited=%v ExitCode=%d; want true, 7",
			after.Panes[0].Exited, after.Panes[0].ExitCode)
	}
}

// A clean exit is 0 and must be distinguishable from a crash, which is the whole
// reason the field is not folded into ExitErr.
func TestACleanExitIsZeroAndACrashIsNot(t *testing.T) {
	m, runners := newFakeMux(t)
	info := mustCreate(t, m)

	runners.at(0).exit(nil)
	waitFor(t, "the pane to be reaped", func() bool {
		got, err := m.Get(t.Context(), info.ID)
		return err == nil && got.Panes[0].Exited
	})

	got, err := m.Get(t.Context(), info.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Panes[0].ExitCode != 0 {
		t.Fatalf("clean exit ExitCode = %d; want 0", got.Panes[0].ExitCode)
	}
	if got.Panes[0].ExitErr != "" {
		t.Fatalf("clean exit carries an error %q; want none", got.Panes[0].ExitErr)
	}
}
