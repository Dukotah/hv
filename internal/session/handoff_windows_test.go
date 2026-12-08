//go:build windows

package session

// The Windows half of the handoff seam. There is nothing to carry panes with on
// this platform, so what is testable is that nothing PRETENDS to.
//
// This file cannot be run from a Linux checkout; `GOOS=windows go build` and
// `go vet` keep it compiling and the Windows CI run executes it.

import (
	"context"
	"errors"
	"testing"
)

// TestPrepareHandoffIsRefusedOnWindowsRatherThanHalfDone.
//
// The dangerous answer here is not an error, it is a success: a PrepareHandoff
// that quiesced the panes and then found it could not exec would leave a daemon
// whose agents have stopped rendering. So the platform check comes FIRST, before
// anything is fenced, and the Mux is untouched afterwards.
func TestPrepareHandoffIsRefusedOnWindowsRatherThanHalfDone(t *testing.T) {
	m, _ := newFakeMux(t)
	ctx := context.Background()
	if _, err := m.Create(ctx, CreateSpec{Name: "work", First: &PaneSpec{Command: []string{"agent"}}}); err != nil {
		t.Fatal(err)
	}
	h, files, err := m.PrepareHandoff()
	if !errors.Is(err, ErrHandoffUnsupportedPlatform) {
		t.Fatalf("PrepareHandoff on Windows = %v, want ErrHandoffUnsupportedPlatform", err)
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

// TestNewDaemonManagerStillWorksOnWindows: the daemon must come up normally on
// a platform that cannot upgrade in place. Only the upgrade is unavailable.
func TestNewDaemonManagerStillWorksOnWindows(t *testing.T) {
	m, rep, err := NewDaemonManager()
	if err != nil {
		t.Fatalf("NewDaemonManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if rep.Adopted {
		t.Fatal("report claims an adoption on a platform with no handoff")
	}
}
