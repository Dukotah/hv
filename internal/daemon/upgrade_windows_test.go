//go:build windows

package daemon

// The Windows upgrader's refusal and abort paths. The success path needs two
// real daemons and a real agent, and is internal/remote's
// upgrade_live_windows_test.go.
//
// This file cannot be run from a Linux checkout. `GOOS=windows go build` and
// `go vet` keep it compiling; it is the Windows CI run that executes it.

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/session"
)

// TestWindowsUpgradeWithNoManagerRefusesAndSaysWhy: a daemon with nothing to
// hand over says so rather than appearing to work.
func TestWindowsUpgradeWithNoManagerRefusesAndSaysWhy(t *testing.T) {
	t.Parallel()
	up := NewUpgrader(UpgradeConfig{Source: nil})
	if ok, why := up.Supported(); ok || why == "" {
		t.Fatalf("Supported() = %v, %q; want a refusal with a reason", ok, why)
	}
	if err := up.Upgrade(context.Background()); err == nil {
		t.Fatal("Upgrade succeeded with no session manager")
	}
}

func TestWindowsUpgradeIsSupportedWithAManager(t *testing.T) {
	t.Parallel()
	if ok, why := NewUpgrader(UpgradeConfig{Source: &winCountingSource{}}).Supported(); !ok {
		t.Fatalf("Supported() = false (%s) with a manager to hand over", why)
	}
}

// winCountingSource hands over an empty handoff and counts the calls.
type winCountingSource struct{ prepared, aborted atomic.Int32 }

func (s *winCountingSource) PrepareHandoff() (*session.Handoff, []*os.File, error) {
	s.prepared.Add(1)
	return &session.Handoff{Version: session.HandoffVersion, Written: time.Now()}, nil, nil
}

func (s *winCountingSource) AbortHandoff() error { s.aborted.Add(1); return nil }

// TestAWindowsSuccessorThatNeverAnswersIsAnAbort: the new daemon starts but
// exits without adopting anything. The upgrade must fail, abort the handoff
// (so the panes resume here), and never exit this process.
func TestAWindowsSuccessorThatNeverAnswersIsAnAbort(t *testing.T) {
	src := &winCountingSource{}
	var exited atomic.Bool
	up := NewUpgrader(UpgradeConfig{
		Source: src,
		// A "successor" that exits at once without reading the handoff.
		Exe:  `C:\Windows\System32\cmd.exe`,
		Args: []string{"cmd.exe", "/c", "exit 7"},
		Exit: func(int) { exited.Store(true) },
	})
	err := up.Upgrade(context.Background())
	if err == nil {
		t.Fatal("Upgrade reported success with a successor that never answered")
	}
	if exited.Load() {
		t.Fatal("the daemon exited although nobody took its panes")
	}
	if src.prepared.Load() != 1 || src.aborted.Load() != 1 {
		t.Fatalf("prepared %d, aborted %d; want 1 and 1: a failed upgrade must resume the panes",
			src.prepared.Load(), src.aborted.Load())
	}
	if !strings.Contains(err.Error(), "new daemon") {
		t.Errorf("the error does not say what went wrong: %v", err)
	}
}

// TestAWindowsSuccessorThatCannotStartIsRefusedBeforeAnythingIsFenced.
func TestAWindowsSuccessorThatCannotStartIsRefusedBeforeAnythingIsFenced(t *testing.T) {
	src := &winCountingSource{}
	up := NewUpgrader(UpgradeConfig{Source: src, Exe: `C:\no\such\hv.exe`, Exit: func(int) {}})
	if err := up.Upgrade(context.Background()); err == nil {
		t.Fatal("Upgrade succeeded with a missing binary")
	}
	if src.prepared.Load() != 0 {
		t.Fatal("the panes were fenced although the new binary could not even be found")
	}
}
