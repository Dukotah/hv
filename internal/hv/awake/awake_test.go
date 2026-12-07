package awake

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/fleet"
)

// noTimers replaces time.AfterFunc so no test in this package can be made flaky
// by a live timer; the linger is driven by an injected clock instead.
type noopStopper struct{}

func (noopStopper) Stop() bool { return true }

func testManager(t *testing.T, f *Fake, now *time.Time, extra ...Option) *Manager {
	t.Helper()
	opts := []Option{
		WithClock(func() time.Time { return *now }),
		WithAfterFunc(func(time.Duration, func()) stopper { return noopStopper{} }),
	}
	opts = append(opts, extra...)
	m := NewManager(f, opts...)
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func working(ids ...string) []fleet.Session {
	out := make([]fleet.Session, 0, len(ids))
	for _, id := range ids {
		out = append(out, fleet.Session{ID: id, Name: id, State: fleet.StateWorking})
	}
	return out
}

func TestParseMode(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    Mode
		wantErr bool
	}{
		{"off", ModeOff, false},
		{"on", ModeOn, false},
		{"agents", ModeAgents, false},
		{"  AGENTS  ", ModeAgents, false},
		{"On", ModeOn, false},
		{"", ModeOff, true},     // empty is NOT silently defaulted
		{"true", ModeOff, true}, // a config typo must be reported
		{"always", ModeOff, true},
	} {
		got, err := ParseMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMode(%q): want error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMode(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestModeOffNeverHolds(t *testing.T) {
	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now)

	if got := m.Mode(); got != ModeOff {
		t.Fatalf("default mode = %q, want off", got)
	}
	// Even an explicit Hold and a fleet full of working agents must not hold.
	if _, err := m.Hold("explicit"); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if err := m.Observe(working("a", "b")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if f.Held() {
		t.Fatal("mode off held the machine awake")
	}
	if f.Acquires() != 0 {
		t.Fatalf("mode off called Acquire %d times", f.Acquires())
	}
	if st := m.Status(); st.Held || st.Line() != "keep-awake: off" {
		t.Fatalf("status = %+v / %q", st, st.Line())
	}
}

func TestModeOnHoldsForDaemonLifetime(t *testing.T) {
	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now)

	if err := m.SetMode(ModeOn); err != nil {
		t.Fatalf("SetMode(on): %v", err)
	}
	if !f.Held() {
		t.Fatal("mode on did not acquire")
	}
	// An idle fleet keeps the hold in mode on: that is the difference from agents.
	if err := m.Observe([]fleet.Session{{ID: "a", State: fleet.StateIdle}}); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !f.Held() {
		t.Fatal("mode on released on an idle fleet")
	}
	if err := m.SetMode(ModeOff); err != nil {
		t.Fatalf("SetMode(off): %v", err)
	}
	if f.Held() {
		t.Fatal("switching to off did not release")
	}
	if f.Acquires() != 1 || f.Releases() != 1 {
		t.Fatalf("acquires=%d releases=%d, want 1/1", f.Acquires(), f.Releases())
	}
}

// TestModeAgentsOnlyHoldsForWorking is the heart of the lane: a merely idle or
// blocked fleet must be allowed to sleep.
func TestModeAgentsOnlyHoldsForWorking(t *testing.T) {
	for _, st := range []fleet.State{
		fleet.StateIdle, fleet.StateNeedsInput, fleet.StateLimitReached,
		fleet.StateDone, fleet.StateUnknown,
	} {
		now := time.Now()
		f := NewFake()
		m := testManager(t, f, &now, WithLinger(0))
		if err := m.SetMode(ModeAgents); err != nil {
			t.Fatalf("SetMode: %v", err)
		}
		if f.Held() {
			t.Fatalf("state %q: held with an empty fleet", st)
		}
		if err := m.Observe([]fleet.Session{{ID: "a", Name: "a", State: st}}); err != nil {
			t.Fatalf("Observe: %v", err)
		}
		if f.Held() {
			t.Fatalf("state %q pinned the machine awake; only %q may", st, fleet.StateWorking)
		}
	}

	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now, WithLinger(0))
	if err := m.SetMode(ModeAgents); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if err := m.Observe(working("beta", "alpha")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !f.Held() {
		t.Fatal("a working agent did not take the hold")
	}
	st := m.Status()
	if len(st.Working) != 2 || st.Working[0] != "alpha" || st.Working[1] != "beta" {
		t.Fatalf("Status.Working = %v, want sorted [alpha beta]", st.Working)
	}
	if !strings.Contains(st.Line(), "working: alpha, beta") {
		t.Fatalf("Status.Line = %q, want it to name who is working", st.Line())
	}
	// Last agent stops: with linger 0 the hold drops at once.
	if err := m.Observe(nil); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if f.Held() {
		t.Fatal("hold survived the last working agent stopping")
	}
}

func TestAgentsLingerDoesNotThrashThenReleases(t *testing.T) {
	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now, WithLinger(60*time.Second))
	if err := m.SetMode(ModeAgents); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if err := m.Observe(working("a")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	// A two-second gap between tool calls must not drop and re-take the hold.
	if err := m.Observe(nil); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	now = now.Add(2 * time.Second)
	if !f.Held() {
		t.Fatal("hold dropped inside the linger window")
	}
	if rem := m.Status().LingerRemaining; rem <= 0 || rem > 60*time.Second {
		t.Fatalf("LingerRemaining = %v, want (0,60s]", rem)
	}
	if !strings.Contains(m.Status().Line(), "lingering") {
		t.Fatalf("Status.Line = %q, want it to mention lingering", m.Status().Line())
	}
	if err := m.Observe(working("a")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if rem := m.Status().LingerRemaining; rem != 0 {
		t.Fatalf("work resuming did not cancel the linger: %v", rem)
	}
	if err := m.Observe(nil); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	now = now.Add(61 * time.Second)
	if st := m.Status(); st.Held {
		t.Fatal("hold survived the linger expiring")
	}
	if f.Acquires() != 1 {
		t.Fatalf("acquires = %d, want 1 (no thrash)", f.Acquires())
	}
	if f.Releases() != 1 {
		t.Fatalf("releases = %d, want 1", f.Releases())
	}
}

func TestLingerExpiresOnTimerSweep(t *testing.T) {
	now := time.Now()
	f := NewFake()
	var fired func()
	m := NewManager(f,
		WithClock(func() time.Time { return now }),
		WithLinger(30*time.Second),
		WithAfterFunc(func(_ time.Duration, fn func()) stopper { fired = fn; return noopStopper{} }),
	)
	t.Cleanup(func() { _ = m.Close() })
	if err := m.SetMode(ModeAgents); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if err := m.Observe(working("a")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if err := m.Observe(nil); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if fired == nil {
		t.Fatal("no linger timer scheduled")
	}
	now = now.Add(30 * time.Second)
	fired()
	if f.Held() {
		t.Fatal("timer sweep did not release the hold")
	}
}

func TestRefCountingAndDoubleRelease(t *testing.T) {
	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now)
	if err := m.SetMode(ModeAgents); err != nil {
		t.Fatalf("SetMode: %v", err)
	}

	rel1, err := m.Hold("pane 1 is working")
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	rel2, err := m.Hold("pane 2 is working")
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if !f.Held() || f.Acquires() != 1 {
		t.Fatalf("held=%v acquires=%d, want held with a single acquire", f.Held(), f.Acquires())
	}
	if got := m.Status().Refs; got != 2 {
		t.Fatalf("Refs = %d, want 2", got)
	}

	// One caller releasing twice must not release the other caller's hold.
	rel1()
	rel1()
	rel1()
	if !f.Held() {
		t.Fatal("a double release dropped another caller's hold")
	}
	if got := m.Status().Refs; got != 1 {
		t.Fatalf("Refs after double release = %d, want 1", got)
	}

	rel2()
	if f.Held() {
		t.Fatal("last release did not drop the hold")
	}
	rel2() // safe to call twice, with nothing left to release
	if f.Releases() != 1 {
		t.Fatalf("releases = %d, want exactly 1", f.Releases())
	}
	if got := m.Status().Refs; got != 0 {
		t.Fatalf("Refs = %d, want 0", got)
	}
}

func TestHoldsSurviveModeRoundTrip(t *testing.T) {
	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now)
	if err := m.SetMode(ModeOn); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	rel, err := m.Hold("long job")
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if err := m.SetMode(ModeOff); err != nil {
		t.Fatalf("SetMode(off): %v", err)
	}
	if f.Held() {
		t.Fatal("off did not release an outstanding hold")
	}
	if err := m.SetMode(ModeOn); err != nil {
		t.Fatalf("SetMode(on): %v", err)
	}
	if !f.Held() {
		t.Fatal("turning the feature back on did not honour the outstanding hold")
	}
	// Mode on has its own standing reference, so releasing the token does not
	// drop the hold; going off does.
	rel()
	if !f.Held() {
		t.Fatal("mode on lost its own standing hold when a token was released")
	}
	if err := m.SetMode(ModeOff); err != nil {
		t.Fatalf("SetMode(off): %v", err)
	}
	if f.Held() {
		t.Fatal("off did not release mode on's standing hold")
	}
}

func TestSetModeRejectsUnknown(t *testing.T) {
	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now)
	if err := m.SetMode(Mode("sometimes")); err == nil {
		t.Fatal("SetMode accepted an unknown mode")
	}
	if m.Mode() != ModeOff {
		t.Fatalf("mode changed to %q on a rejected SetMode", m.Mode())
	}
}

// TestCloseAlwaysReleases is the safety property: no mode may leave the machine
// pinned awake after hv exits, even with references still outstanding.
func TestCloseAlwaysReleases(t *testing.T) {
	for _, mode := range Modes() {
		f := NewFake()
		now := time.Now()
		m := NewManager(f,
			WithClock(func() time.Time { return now }),
			WithAfterFunc(func(time.Duration, func()) stopper { return noopStopper{} }),
		)
		if err := m.SetMode(mode); err != nil {
			t.Fatalf("%s: SetMode: %v", mode, err)
		}
		if _, err := m.Hold("leaked on purpose"); err != nil {
			t.Fatalf("%s: Hold: %v", mode, err)
		}
		if err := m.Observe(working("a")); err != nil {
			t.Fatalf("%s: Observe: %v", mode, err)
		}
		if err := m.Close(); err != nil {
			t.Fatalf("%s: Close: %v", mode, err)
		}
		if f.Held() {
			t.Fatalf("mode %q: Close left the hold taken; the machine would never sleep again", mode)
		}
		if err := m.Close(); err != nil {
			t.Fatalf("%s: second Close: %v", mode, err)
		}
		// A closed manager refuses further use rather than quietly re-acquiring.
		if _, err := m.Hold("after close"); err == nil {
			t.Fatalf("%s: Hold succeeded after Close", mode)
		}
		if err := m.Observe(working("b")); err == nil {
			t.Fatalf("%s: Observe succeeded after Close", mode)
		}
		if err := m.SetMode(ModeOn); err == nil {
			t.Fatalf("%s: SetMode succeeded after Close", mode)
		}
		if f.Held() {
			t.Fatalf("mode %q: a post-Close call re-acquired the hold", mode)
		}
	}
}

func TestDegradedWSLPathNeverClaimsSuccess(t *testing.T) {
	now := time.Now()
	f := NewFake()
	f.Mechanism = "wsl-bridge"
	f.AcquireErr = WSLDegradedError()
	m := testManager(t, f, &now)
	if err := m.SetMode(ModeOn); err == nil {
		t.Fatal("SetMode(on) reported success on a degraded platform")
	} else if d, ok := Degraded(err); !ok {
		t.Fatalf("error %v is not a *DegradedError", err)
	} else if !strings.Contains(d.Fix, HelperEnv) {
		t.Fatalf("degraded fix %q does not name %s", d.Fix, HelperEnv)
	}
	// The mode change still sticks: the user asked for it.
	if m.Mode() != ModeOn {
		t.Fatalf("mode = %q, want on", m.Mode())
	}
	st := m.Status()
	if st.Held {
		t.Fatal("Status claims a hold the mechanism refused")
	}
	if !st.Degraded {
		t.Fatal("Status does not report the degradation")
	}
	if !strings.Contains(st.Limitation, "Windows power management") {
		t.Fatalf("limitation %q does not name the real limitation", st.Limitation)
	}
	line := st.Line()
	for _, want := range []string{"DEGRADED", "wsl-bridge", "fix:"} {
		if !strings.Contains(line, want) {
			t.Fatalf("Status.Line = %q, want it to contain %q", line, want)
		}
	}
	// Hold also surfaces the error rather than silently no-opping.
	if _, err := m.Hold("agents working"); err == nil {
		t.Fatal("Hold reported success on a degraded platform")
	}
	// Going back to off clears the degraded report.
	if err := m.SetMode(ModeOff); err != nil {
		t.Fatalf("SetMode(off): %v", err)
	}
	if m.Status().Degraded {
		t.Fatal("degraded state outlived mode off")
	}
}

func TestDegradedInhibitorContract(t *testing.T) {
	inh := DegradedInhibitor(WSLDegradedError())
	if inh.Name() != "wsl-bridge" {
		t.Fatalf("Name = %q", inh.Name())
	}
	err := inh.Acquire("why")
	if err == nil {
		t.Fatal("degraded inhibitor claimed to acquire")
	}
	if _, ok := Degraded(err); !ok {
		t.Fatalf("error %v is not a *DegradedError", err)
	}
	if inh.Held() {
		t.Fatal("degraded inhibitor reports Held")
	}
	if err := inh.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := inh.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
	// A nil error must not panic.
	if DegradedInhibitor(nil).Acquire("x") == nil {
		t.Fatal("DegradedInhibitor(nil) claimed to acquire")
	}
}

func TestUnsupportedInhibitorContract(t *testing.T) {
	inh := Unsupported("")
	if inh.Name() != "unsupported" {
		t.Fatalf("Name = %q", inh.Name())
	}
	err := inh.Acquire("why")
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("error %v does not wrap ErrUnsupported", err)
	}
	if _, ok := Degraded(err); ok {
		t.Fatal("unsupported must not be reported as degraded; nothing is pretending to hold")
	}
	if inh.Held() || inh.Release() != nil || inh.Release() != nil {
		t.Fatal("unsupported inhibitor contract broken")
	}
	// A nil Inhibitor is replaced rather than panicking.
	m := NewManager(nil)
	t.Cleanup(func() { _ = m.Close() })
	if err := m.SetMode(ModeOn); err == nil {
		t.Fatal("nil inhibitor claimed to hold")
	}
	if m.Status().Held {
		t.Fatal("nil inhibitor reports a hold")
	}
}

func TestReleaseErrorIsReportedNotSwallowed(t *testing.T) {
	now := time.Now()
	f := NewFake()
	f.ReleaseErr = errors.New("boom")
	m := testManager(t, f, &now)
	if err := m.SetMode(ModeOn); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	err := m.SetMode(ModeOff)
	if err == nil {
		t.Fatal("release error was swallowed")
	}
	// The hold is still considered dropped: believing we hold would be worse.
	if f.Held() {
		t.Fatal("mechanism still held after a failing release")
	}
}

func TestFakeContract(t *testing.T) {
	f := NewFake()
	if err := f.Release(); err != nil {
		t.Fatalf("Release before Acquire: %v", err)
	}
	if err := f.Acquire("one"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := f.Acquire("two"); err != nil {
		t.Fatalf("idempotent Acquire: %v", err)
	}
	if f.Acquires() != 1 {
		t.Fatalf("acquires = %d, want 1", f.Acquires())
	}
	if got := f.Reasons(); len(got) != 1 || got[0] != "one" {
		t.Fatalf("reasons = %v", got)
	}
	if err := f.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := f.Release(); err != nil {
		t.Fatalf("double Release: %v", err)
	}
	if f.Releases() != 1 {
		t.Fatalf("releases = %d, want 1", f.Releases())
	}
}

func TestStatusLineShapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   Status
		want string
	}{
		{"off", Status{Mode: ModeOff}, "keep-awake: off"},
		{"held", Status{Mode: ModeOn, Held: true, Refs: 1, Mechanism: "x"},
			"keep-awake: held via x (mode=on, refs=1)"},
		{"idle", Status{Mode: ModeAgents, Mechanism: "x"},
			"keep-awake: idle (mode=agents, x)"},
		{"error", Status{Mode: ModeOn, Mechanism: "x", Err: "nope"},
			"keep-awake: NOT held (mode=on, x): nope"},
	} {
		if got := tc.st.Line(); got != tc.want {
			t.Errorf("%s: Line = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestConfigHelperPathAndDescribe(t *testing.T) {
	cfg := Config{}
	if got := cfg.helperPath(); got != "" {
		t.Fatalf("helperPath with nothing set = %q", got)
	}
	t.Setenv(HelperEnv, `C:\tools\hv-awake.exe`)
	got := Config{}.helperPath()
	// Under WSL the Windows path is translated; elsewhere it passes through.
	if got != `C:\tools\hv-awake.exe` && got != "/mnt/c/tools/hv-awake.exe" {
		t.Fatalf("helperPath = %q", got)
	}
	// An explicit path wins over the environment.
	if got := (Config{HelperPath: "/mnt/c/other.exe"}).helperPath(); got != "/mnt/c/other.exe" {
		t.Fatalf("explicit HelperPath = %q", got)
	}
	if d := Describe(Config{}); d == "" {
		t.Fatal("Describe returned nothing")
	}
	if cfg.reason() == "" {
		t.Fatal("default reason is empty")
	}
	if got := (Config{Reason: "mine"}).reason(); got != "mine" {
		t.Fatalf("reason = %q", got)
	}
	if !Available() && Describe(Config{}) == "" {
		t.Fatal("inconsistent platform report")
	}
	// New never returns nil and never claims to hold before Acquire.
	inh := New(Config{})
	if inh == nil || inh.Held() {
		t.Fatalf("New(Config{}) = %v, held=%v", inh, inh.Held())
	}
}

func TestRunHelperReleasesOnStdinEOF(t *testing.T) {
	f := NewFake()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out strings.Builder
	done := make(chan error, 1)
	go func() { done <- runHelperWith(context.Background(), f, "because", r, &out) }()

	deadline := time.Now().Add(2 * time.Second)
	for !f.Held() {
		if time.Now().After(deadline) {
			t.Fatal("helper never acquired")
		}
		time.Sleep(time.Millisecond)
	}
	// Closing the write end is what hv dying looks like, SIGKILL included.
	w.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runHelperWith: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not exit on stdin EOF")
	}
	if f.Held() {
		t.Fatal("helper exited still holding; an orphaned hold would keep the laptop awake forever")
	}
	if !strings.Contains(out.String(), "holding via fake") ||
		!strings.Contains(out.String(), "released fake") {
		t.Fatalf("helper output = %q", out.String())
	}
}

func TestRunHelperReleasesOnContextCancel(t *testing.T) {
	f := NewFake()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// nil stdin: the only exit is the context.
	go func() { done <- runHelperWith(ctx, f, "because", nil, io.Discard) }()
	deadline := time.Now().Add(2 * time.Second)
	for !f.Held() {
		if time.Now().After(deadline) {
			t.Fatal("helper never acquired")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runHelperWith: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not exit on context cancel")
	}
	if f.Held() {
		t.Fatal("helper exited still holding")
	}
}

func TestRunHelperSurfacesAcquireFailure(t *testing.T) {
	f := NewFake()
	f.AcquireErr = WSLDegradedError()
	err := runHelperWith(context.Background(), f, "because", strings.NewReader(""), io.Discard)
	if err == nil {
		t.Fatal("helper reported success when the hold was refused")
	}
	if _, ok := Degraded(err); !ok {
		t.Fatalf("error %v is not a *DegradedError", err)
	}
}

func TestConcurrentUseIsRaceFree(t *testing.T) {
	now := time.Now()
	f := NewFake()
	m := testManager(t, f, &now, WithLinger(time.Second))
	if err := m.SetMode(ModeAgents); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				rel, _ := m.Hold("concurrent")
				_ = m.Observe(working("a"))
				_ = m.Status()
				rel()
				rel()
				_ = m.Observe(nil)
				if i%2 == 0 {
					_ = m.SetMode(ModeOn)
				} else {
					_ = m.SetMode(ModeAgents)
				}
			}
		}(i)
	}
	wg.Wait()
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if f.Held() {
		t.Fatal("Close left the hold taken after concurrent use")
	}
}
