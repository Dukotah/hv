//go:build windows

package session

// The Windows half of the handoff seam: the ConPTY runner's fence, and the
// refusals that keep a handoff from ever being half done. The whole upgrade,
// across two real daemon processes, is internal/remote's
// upgrade_live_windows_test.go.
//
// This file cannot be run from a Linux checkout; `GOOS=windows go build` and
// `go vet` keep it compiling and the Windows CI run executes it.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/pane"
)

// TestAPaneThatCannotBeFencedIsRefusedByNameAndNothingIsLeftQuiesced: a Mux
// whose panes are not ConPTY runners (here, fakes) must refuse the handoff
// before disturbing anything, and stay usable.
func TestAPaneThatCannotBeFencedIsRefusedByNameAndNothingIsLeftQuiesced(t *testing.T) {
	m, _ := newFakeMux(t)
	ctx := context.Background()
	if _, err := m.Create(ctx, CreateSpec{Name: "work", First: &PaneSpec{Command: []string{"agent"}}}); err != nil {
		t.Fatal(err)
	}
	h, files, err := m.PrepareHandoff()
	if !errors.Is(err, ErrNotHandoffCapable) {
		t.Fatalf("PrepareHandoff with a fake pane = %v, want ErrNotHandoffCapable", err)
	}
	if h != nil || files != nil {
		t.Fatal("a refused handoff still returned state")
	}
	if m.HandoffPending() {
		t.Fatal("a refused handoff left the Mux quiesced; its panes would never render again")
	}
	if _, err := m.NewPane(ctx, "s1", PaneSpec{Command: []string{"agent"}}); err != nil {
		t.Fatalf("the Mux is unusable after a refused handoff: %v", err)
	}
}

// TestNewDaemonManagerStillWorksWithNoHandoff: an ordinary start.
func TestNewDaemonManagerStillWorksWithNoHandoff(t *testing.T) {
	m, rep, err := NewDaemonManager()
	if err != nil {
		t.Fatalf("NewDaemonManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if rep.Adopted {
		t.Fatal("report claims an adoption with no handoff")
	}
}

// TestTheConPTYFenceStopsOutputWithoutLosingIt: after quiesce the pump has
// stopped consuming, so output the agent writes meanwhile is NOT in the
// emulator; after resume it is. Nothing read before the fence is lost, and
// nothing written during it is dropped.
func TestTheConPTYFenceStopsOutputWithoutLosingIt(t *testing.T) {
	backend := pane.NewVT(80, 24, 100)
	r, err := startPTYRunner(pane.Config{
		Command: `C:\Windows\System32\cmd.exe`, Cols: 80, Rows: 24, Backend: backend,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	cr := r.(*conptyRunner)
	if cr.conErr != nil {
		t.Fatalf("this Windows build's pseudoconsole is not one winconpty recognises: %v", cr.conErr)
	}
	screen := func() string { return backend.Render() }
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s; screen:\n%s", what, screen())
	}

	if _, err := r.Write([]byte("echo ONE-%OS%\r")); err != nil {
		t.Fatal(err)
	}
	waitFor("output before the fence", func() bool { return strings.Contains(screen(), "ONE-Windows_NT") })

	if err := cr.quiesce(); err != nil {
		t.Fatalf("quiesce: %v", err)
	}
	if _, err := r.Write([]byte("echo TWO-%OS%\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if strings.Contains(screen(), "TWO-Windows_NT") {
		t.Fatal("output reached the emulator through a fenced pump: a snapshot would miss whatever the successor then reads")
	}
	var hp HandoffPane
	if _, err := cr.describeHandoff(&hp); err != nil || hp.Win == nil || hp.Win.Signal == 0 || hp.Win.Process == 0 {
		t.Fatalf("describeHandoff = %+v, %v", hp.Win, err)
	}

	if err := cr.resume(); err != nil {
		t.Fatalf("resume: %v", err)
	}
	waitFor("the output written during the fence, after resume", func() bool {
		return strings.Contains(screen(), "TWO-Windows_NT")
	})
}
