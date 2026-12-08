package pane

import (
	"fmt"
	"sync"
	"testing"
)

// TestVTSnapshotWindowIsPerCallAndRaceFree pins the fix for a wiring hazard the
// daemon would otherwise inherit.
//
// snapshot.fetch carries a per-request ScrollbackLines. Serving it by writing a
// field on the backend and then calling Snapshot() is wrong twice over: the
// write happens on the connection's goroutine with no lock while the pump is
// writing (a data race), and with two clients attached to one pane, whoever
// writes last decides what both of them get. [VT.SnapshotWindow] takes the
// window as an argument instead, under the same lock as the grid copy.
func TestVTSnapshotWindowIsPerCallAndRaceFree(t *testing.T) {
	t.Parallel()
	v := NewVT(20, 3, 0)
	defer v.Close()
	for i := 0; i < 60; i++ {
		mustWrite(t, v, fmt.Sprintf("line %d\r\n", i))
	}

	for _, want := range []int{1, 5, 25} {
		s, err := v.SnapshotWindow(want)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Scrollback) != want {
			t.Fatalf("SnapshotWindow(%d) carried %d lines", want, len(s.Scrollback))
		}
		if s.Bounds.Lines != want {
			t.Fatalf("SnapshotWindow(%d) reported Bounds.Lines = %d", want, s.Bounds.Lines)
		}
	}
	if s, err := v.SnapshotWindow(-1); err != nil {
		t.Fatal(err)
	} else if len(s.Scrollback) != 0 {
		t.Fatalf("SnapshotWindow(-1) carried %d lines, want none", len(s.Scrollback))
	}
	// A per-call window must not become the pane's default.
	if got := v.SnapshotScrollbackLines(); got != 0 {
		t.Fatalf("the pane default changed to %d; the window is per call", got)
	}
	if s, err := v.Snapshot(); err != nil {
		t.Fatal(err)
	} else if len(s.Scrollback) == 0 {
		t.Fatal("Snapshot() after a windowed fetch carried no scrollback; the default was clobbered")
	}

	// Two clients asking for different windows at once, against a live pump.
	var wg sync.WaitGroup
	for _, want := range []int{2, 40} {
		wg.Add(1)
		go func(want int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				s, err := v.SnapshotWindow(want)
				if err != nil {
					t.Error(err)
					return
				}
				if len(s.Scrollback) > want {
					t.Errorf("a client asking for %d lines received %d", want, len(s.Scrollback))
					return
				}
			}
		}(want)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			mustWrite(t, v, fmt.Sprintf("more %d\r\n", i))
		}
	}()
	wg.Wait()
}
