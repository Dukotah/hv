//go:build linux || darwin

package awake

import (
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/platform"
)

// TestStartGraceCatchesAHolderThatDiesAtOnce is the hole the start-grace window
// closes. exec.Start succeeding proves only that a process was created:
// `systemd-inhibit` with no systemd to talk to, and a Windows helper that
// cannot take the execution state, both start cleanly and exit milliseconds
// later. Without this window Acquire returned nil, the Manager recorded a hold
// it did not have, and the machine suspended mid-run.
//
// `true` is the holder here: harmless, and it exits immediately, which is
// exactly the failure shape.
func TestStartGraceCatchesAHolderThatDiesAtOnce(t *testing.T) {
	s := pipeSpec(t, "true")
	s.StartGrace = defaultStartGrace
	p := newProcInhibitor(s)
	t.Cleanup(func() { _ = p.Release() })

	err := p.Acquire("because")
	if err == nil {
		t.Fatal("Acquire reported success for a holder that was already dead")
	}
	if !strings.Contains(err.Error(), "exited immediately") {
		t.Fatalf("error = %v, want it to name the immediate exit", err)
	}
	if p.Held() {
		t.Fatal("Held() true after a holder that died at once")
	}
	if p.current() != nil {
		t.Fatal("a dead child is still recorded as current")
	}
}

// TestStartGraceDoesNotPenaliseAHealthyHolder: the window must cost nothing in
// correctness terms for a holder that stays up, and must not be mistaken for
// a hold that failed.
func TestStartGraceDoesNotPenaliseAHealthyHolder(t *testing.T) {
	s := pipeSpec(t, "cat")
	s.StartGrace = 20 * time.Millisecond
	p := newProcInhibitor(s)
	t.Cleanup(func() { _ = p.Release() })
	if err := p.Acquire("because"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !p.Held() {
		t.Fatal("a healthy holder is not held")
	}
}

// TestDegradeWrapsAStartFailure: the WSL bridge sets spec.Degrade so that "the
// helper would not run" reaches the operator as a *DegradedError with the fix
// attached. Without it, `hv keep-awake` would exit 1 with a bare exec error and
// no instructions, for the single most likely configuration mistake in this
// lane.
func TestDegradeWrapsAStartFailure(t *testing.T) {
	s := pipeSpec(t, "true")
	s.StartGrace = defaultStartGrace
	s.Degrade = func(err error) error {
		return &DegradedError{Mechanism: "wsl-bridge", Limitation: err.Error(), Fix: wslFix}
	}
	p := newProcInhibitor(s)
	t.Cleanup(func() { _ = p.Release() })

	d, ok := Degraded(p.Acquire("because"))
	if !ok {
		t.Fatal("a start failure did not surface as a *DegradedError")
	}
	if !strings.Contains(d.Fix, HelperEnv) {
		t.Fatalf("fix %q does not say what to do", d.Fix)
	}
	if p.Held() {
		t.Fatal("held after a degraded acquire")
	}
}

// TestManagerSurfacesADegradedStartFailure ties the two halves together: a
// helper that will not stay running must read as DEGRADED in `hv status`, with
// the fix, rather than as a silent idle.
func TestManagerSurfacesADegradedStartFailure(t *testing.T) {
	s := pipeSpec(t, "true")
	s.StartGrace = defaultStartGrace
	s.Degrade = func(err error) error {
		return &DegradedError{Mechanism: "wsl-bridge", Limitation: err.Error(), Fix: wslFix}
	}
	m := NewManager(newProcInhibitor(s))
	t.Cleanup(func() { _ = m.Close() })

	if err := m.SetMode(ModeOn); err == nil {
		t.Fatal("SetMode(on) claimed success with a holder that will not stay up")
	}
	st := m.Status()
	if !st.Degraded || st.Held {
		t.Fatalf("Status = %+v, want degraded and not held", st)
	}
	if line := st.Line(); !strings.Contains(line, "DEGRADED") || !strings.Contains(line, "fix:") {
		t.Fatalf("Line = %q", line)
	}
}

// TestReleaseEscalatesPastSIGTERM is the roadmap's "no orphaned keep-awake"
// gate at the process level. platform.KillProcessTree signals SIGTERM only, so
// a holder that ignores it, and that is not reading the lifetime pipe either,
// would stay alive holding the inhibitor while hv believed it had released.
// Before the escalation, Release waited two seconds and then simply gave up on
// it. Costs ~2s of real time, deliberately: this is the bug that pins a laptop
// awake forever.
//
// The holder is this test binary re-executed into stubbornHolder, not a shell:
// `trap "" TERM` behaviour varies between /bin/sh implementations, and a test
// that quietly stops being stubborn would pass without exercising anything.
func TestReleaseEscalatesPastSIGTERM(t *testing.T) {
	// The holder reports readiness by creating this file, so the SIGTERM is
	// sent only once the ignore is genuinely installed. t.TempDir is the only
	// thing this test writes.
	ready := filepath.Join(t.TempDir(), "ready")
	p := newProcInhibitor(spec{
		Name:     "stubborn",
		Lifetime: "none, on purpose",
		Build: func(string) (*exec.Cmd, io.Closer, error) {
			r, w, err := os.Pipe()
			if err != nil {
				return nil, nil, err
			}
			cmd := exec.Command(os.Args[0], "-test.run=TestStubbornHolderHelper")
			cmd.Env = append(os.Environ(), stubbornEnv+"="+ready)
			cmd.Stdin = r
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
			return cmd, pipeCloser{r: r, w: w}, nil
		},
	})
	if err := p.Acquire("because"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	c := p.current()
	if c == nil {
		t.Fatal("no holder after Acquire")
	}
	t.Cleanup(func() {
		_ = p.Release()
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
	})
	waitFor(t, "the stubborn holder to install its SIGTERM ignore", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})

	// Prove the holder really is stubborn, so the assertion below cannot pass
	// vacuously against a process that SIGTERM would have killed anyway.
	_ = platform.KillProcessTree(c.cmd.Process.Pid)
	select {
	case <-c.done:
		t.Fatal("the holder died of SIGTERM; the escalation path would not be exercised")
	case <-time.After(300 * time.Millisecond):
	}

	start := time.Now()
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if p.Held() {
		t.Fatal("still held after Release")
	}
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stubborn holder outlived Release: an orphan would keep this machine awake forever")
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("Release took %s", d)
	}
}

const stubbornEnv = "HV_AWAKE_TEST_STUBBORN_HOLDER"

// TestStubbornHolderHelper is not a test. It is the child process for
// TestReleaseEscalatesPastSIGTERM: it ignores SIGTERM, never reads stdin, and
// can therefore only be stopped by SIGKILL. Without the env var it returns at
// once, so an ordinary `go test` run does nothing here.
func TestStubbornHolderHelper(t *testing.T) {
	path := os.Getenv(stubbornEnv)
	if path == "" {
		return
	}
	signal.Ignore(syscall.SIGTERM)
	if err := os.WriteFile(path, []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Minute)
}

// TestProcInhibitorLeaksNoGoroutines: one reaper goroutine per hold is the
// design, so an acquire/release cycle must return to the baseline rather than
// accumulating one per transition — in ModeAgents that is one per burst of
// agent work, all day.
func TestProcInhibitorLeaksNoGoroutines(t *testing.T) {
	s := pipeSpec(t, "cat")
	p := newProcInhibitor(s)
	t.Cleanup(func() { _ = p.Release() })

	settle := func() int {
		for i := 0; i < 200; i++ {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
		return runtime.NumGoroutine()
	}
	base := settle()
	for i := 0; i < 8; i++ {
		if err := p.Acquire("because"); err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if err := p.Release(); err != nil {
			t.Fatalf("Release: %v", err)
		}
	}
	if got := settle(); got > base+2 {
		t.Fatalf("goroutines %d -> %d after 8 acquire/release cycles", base, got)
	}
}
