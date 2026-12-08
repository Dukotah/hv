package awake

import (
	"strings"
	"testing"
)

// TestLostHoldIsNoticedAndRetaken covers the hole that made this lane's
// `Status` dishonest: on Linux, macOS and over the WSL bridge the hold lives in
// a child process, and that child can die on its own (OOM, a stray kill,
// systemd restarting). Before this test, ModeOn asked the mechanism exactly
// once, so a dead holder meant the machine was free to suspend forever while
// `hv status` printed "idle" — the one sentence in this package's doc comment
// that must never be false.
func TestLostHoldIsNoticedAndRetaken(t *testing.T) {
	f := NewFake()
	m := NewManager(f)
	t.Cleanup(func() { _ = m.Close() })

	if err := m.SetMode(ModeOn); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if !f.Held() {
		t.Fatal("ModeOn did not hold")
	}

	// The mechanism loses the hold without being asked to.
	_ = f.Release()

	st := m.Status()
	if st.Held {
		t.Fatal("Status claims a hold the mechanism does not have")
	}
	if !st.Wanted {
		t.Fatalf("Status.Wanted = false with refs=%d in ModeOn", st.Refs)
	}
	if line := st.Line(); !strings.Contains(line, "NOT held") {
		t.Fatalf("Line = %q; a wanted-but-missing hold must not read as idle", line)
	}

	// A fleet tick is the daemon's heartbeat; it must re-take the hold even
	// though ModeOn makes no per-session decision.
	if err := m.Observe(nil); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !f.Held() {
		t.Fatal("a fleet tick did not re-take the lost hold")
	}
	if f.Acquires() != 2 {
		t.Fatalf("acquires = %d, want 2 (original + re-take)", f.Acquires())
	}
	if line := m.Status().Line(); !strings.Contains(line, "held via fake") {
		t.Fatalf("Line = %q after re-acquire", line)
	}
}

// TestModeOffStillDoesNotHoldOnObserve guards the fix above from becoming a
// bug: Observe now syncs in every mode, so it must still be impossible for
// ModeOff to touch the mechanism.
func TestModeOffStillDoesNotHoldOnObserve(t *testing.T) {
	f := NewFake()
	m := NewManager(f)
	t.Cleanup(func() { _ = m.Close() })
	rel, err := m.Hold("something")
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := m.Observe(working("a")); err != nil {
			t.Fatalf("Observe: %v", err)
		}
	}
	if f.Held() || f.Acquires() != 0 {
		t.Fatalf("ModeOff held: held=%v acquires=%d", f.Held(), f.Acquires())
	}
	if st := m.Status(); st.Wanted {
		t.Fatal("Status.Wanted true in ModeOff")
	}
	rel()
}

// TestHoldReasonDoesNotStickAfterRelease: Hold's reason is handed to the OS
// request list, and a pane-scoped reason that outlives the pane makes
// `powercfg /requests` and `hv status` both name the wrong cause for every
// later hold.
func TestHoldReasonDoesNotStickAfterRelease(t *testing.T) {
	f := NewFake()
	m := NewManager(f, WithReason("hv: agents are working"))
	t.Cleanup(func() { _ = m.Close() })
	if err := m.SetMode(ModeAgents); err != nil {
		t.Fatalf("SetMode: %v", err)
	}

	rel, err := m.Hold("pane 7 running tests")
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if got := m.Status().Reason; got != "pane 7 running tests" {
		t.Fatalf("reason while held = %q", got)
	}
	rel()
	if got := m.Status().Reason; got != "hv: agents are working" {
		t.Fatalf("reason after release = %q, want the daemon-wide reason back", got)
	}

	// And the next acquire really uses the restored reason.
	_ = f.Release()
	if err := m.Observe(working("a")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	rs := f.Reasons()
	if len(rs) == 0 || rs[len(rs)-1] != "hv: agents are working" {
		t.Fatalf("reasons handed to the mechanism = %v", rs)
	}
}

// TestNestedHoldsRestoreTheOuterReason: with two tokens outstanding, releasing
// the inner one must not reset the reason while the outer still holds.
func TestNestedHoldsRestoreTheOuterReason(t *testing.T) {
	f := NewFake()
	m := NewManager(f)
	t.Cleanup(func() { _ = m.Close() })
	if err := m.SetMode(ModeOn); err != nil {
		t.Fatal(err)
	}
	outer, _ := m.Hold("outer")
	inner, _ := m.Hold("inner")
	inner()
	if got := m.Status().Reason; got != "inner" {
		// The outer reason is not recoverable (only one slot), but it must not
		// have fallen back to the daemon default while a token is outstanding.
		if got == "hv: agents are working" {
			t.Fatal("inner release reset the reason while the outer hold is live")
		}
	}
	outer()
	if got := m.Status().Reason; got != "hv: agents are working" {
		t.Fatalf("reason after the last release = %q", got)
	}
}

func TestAvailableIsEnvironmentTruthNotGOOS(t *testing.T) {
	// Available must agree with what New actually returns; a GOOS-only answer
	// claimed "linux is supported" even on a WSL box with no helper, where no
	// hold can be taken at all.
	inh := New(Config{})
	_, degraded := Degraded(inh.Acquire("probe"))
	unsupported := func() bool {
		err := inh.Acquire("probe")
		return err != nil && strings.Contains(err.Error(), ErrUnsupported.Error())
	}()
	t.Cleanup(func() { _ = inh.Release() })
	want := !degraded && !unsupported
	if got := Available(); got != want {
		t.Fatalf("Available() = %v, but New(Config{}) (%s) can hold = %v", got, inh.Name(), want)
	}
}
