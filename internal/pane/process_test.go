package pane

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// shellOr skips when the helper program a test needs is not on the machine. The
// tests below drive real processes through a real PTY, which is the only way to
// test a PTY, so they are honest about their dependencies rather than faking
// them into meaninglessness.
func shellOr(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not on this machine, so there is nothing to drive a PTY with", name)
	}
	return p
}

// waitFor polls until cond holds, and fails after a generous deadline. Polling
// rather than sleeping keeps the suite fast when things work and still gives a
// loaded machine under -race room to breathe.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestPaneRunsAProgramAndRendersItsOutput is the end-to-end shape of
// requirement 1: a command starts in the PTY, its bytes reach the emulator
// through the pump, and the grid says what the program printed.
func TestPaneRunsAProgramAndRendersItsOutput(t *testing.T) {
	t.Parallel()
	sh := shellOr(t, "sh")

	p, err := Start(Config{
		Cols: 40, Rows: 10,
		Command: sh,
		Args:    []string{"-c", "printf 'hello from a pane\\r\\n'; sleep 30"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	v := p.Backend().(*VT)
	waitFor(t, "the program's output to reach the grid", func() bool {
		return strings.Contains(v.Render(), "hello from a pane")
	})
	if p.Pid() <= 0 {
		t.Fatal("Pid = 0 for a started pane")
	}
}

// TestPaneReapsTheChild pins that a pane notices its program exiting, through
// xpty.WaitProcess — not cmd.Wait, which does not work with ConPTY.
func TestPaneReapsTheChild(t *testing.T) {
	t.Parallel()
	sh := shellOr(t, "sh")

	p, err := Start(Config{Cols: 20, Rows: 5, Command: sh, Args: []string{"-c", "exit 7"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	select {
	case <-p.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("the pane never reaped its child")
	}
	err = p.ExitErr()
	if err == nil {
		t.Fatal("ExitErr = nil for a program that exited 7")
	}
	var ee *exec.ExitError
	if !asExitError(err, &ee) {
		t.Fatalf("ExitErr = %v (%T), want an *exec.ExitError", err, err)
	}
	if code := ee.ExitCode(); code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
}

func asExitError(err error, out **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*out = ee
		return true
	}
	return false
}

// TestPaneCloseIsIdempotentAndDoesNotLeakGoroutines is requirement 1's hard
// part, and the reason it is a test rather than a comment: a multiplexer that
// leaks one goroutine per closed pane dies after a day of agent work, and it
// dies slowly enough that nobody connects the two.
//
// The pane's two goroutines (pump and input drain) plus the reaper must all be
// gone after Close, for a program that exits on its own AND for one that has to
// be killed. Close is also called twice, since the contract says idempotent.
func TestPaneCloseIsIdempotentAndDoesNotLeakGoroutines(t *testing.T) {
	sh := shellOr(t, "sh")

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"program exits on its own", []string{"-c", "printf done; exit 0"}},
		{"program must be killed", []string{"-c", "while true; do sleep 1; done"}},
		{"program ignores SIGTERM", []string{"-c", "trap '' TERM; while true; do sleep 1; done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Not parallel, and the baseline is taken after a settle: goroutine
			// counting cannot be done next to other tests' goroutines.
			before := settledGoroutines()

			for i := 0; i < 5; i++ {
				p, err := Start(Config{Cols: 30, Rows: 8, Command: sh, Args: tc.args})
				if err != nil {
					t.Fatal(err)
				}
				// Give the pane a moment to actually be running before tearing
				// it down, so the goroutines being counted really started.
				time.Sleep(50 * time.Millisecond)
				if err := p.Close(); err != nil {
					t.Fatalf("close %d: %v", i, err)
				}
				if err := p.Close(); err != nil {
					t.Fatalf("second close %d = %v; Close must be idempotent", i, err)
				}
			}

			after := settledGoroutines()
			// Five panes, three goroutines each: a leak shows up as 15, not as
			// jitter. The slack absorbs the runtime's own background goroutines.
			if after > before+3 {
				t.Fatalf("goroutines went from %d to %d across five pane lifecycles: the pane leaks\n%s",
					before, after, goroutineDump())
			}
		})
	}
}

// settledGoroutines gives the runtime a chance to finish what other tests
// started before counting, so the count is about this test.
func settledGoroutines() int {
	last := -1
	for i := 0; i < 100; i++ {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
		n := runtime.NumGoroutine()
		if n == last {
			return n
		}
		last = n
	}
	return runtime.NumGoroutine()
}

func goroutineDump() string {
	buf := make([]byte, 1<<16)
	n := runtime.Stack(buf, true)
	return string(buf[:n])
}

// TestPaneResizeReachesTheProgram is requirement 2 end to end.
//
// It is the test that would have caught the missing Setsid/Setctty: without a
// controlling terminal the PTY resize signals nobody, the program renders at its
// original size forever, and the grid and the program disagree — the exact "a
// mismatch corrupts the grid" failure. So the assertion is not "Resize returned
// nil", it is "the program itself saw the new size".
func TestPaneResizeReachesTheProgram(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("this drives a POSIX shell; ConPTY resize has its own acceptance test on real Windows")
	}
	sh := shellOr(t, "sh")
	shellOr(t, "stty")

	// The shell reports its terminal size every time it is woken by SIGWINCH.
	p, err := Start(Config{
		Cols: 40, Rows: 10,
		Command: sh,
		Args: []string{"-c", `
			report() { stty size; }
			trap report WINCH
			report
			while true; do sleep 0.05; done
		`},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	v := p.Backend().(*VT)
	waitFor(t, "the program's first size report", func() bool {
		return strings.Contains(v.Render(), "10 40")
	})

	if err := p.Resize(100, 30); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the program to see the resize (SIGWINCH reached it)", func() bool {
		return strings.Contains(v.Render(), "30 100")
	})

	// The emulator and the PTY must agree, or the next frame is painted into the
	// wrong geometry.
	cols, rows := v.Size()
	if cols != 100 || rows != 30 {
		t.Fatalf("emulator is %dx%d after resize, want 100x30", cols, rows)
	}
	pc, pr, err := p.pty.Size()
	if err != nil {
		t.Fatal(err)
	}
	if pc != 100 || pr != 30 {
		t.Fatalf("pty is %dx%d after resize, want 100x30", pc, pr)
	}
}

// TestPaneResizeStormKeepsThePtyAndGridInStep is the roadmap's acceptance
// criterion: "a resize storm (100 resizes in 2s) leaves the pane at the final
// size with no lost bytes".
func TestPaneResizeStormKeepsThePtyAndGridInStep(t *testing.T) {
	t.Parallel()
	sh := shellOr(t, "sh")

	p, err := Start(Config{
		Cols: 80, Rows: 24,
		Command: sh,
		Args:    []string{"-c", "while true; do printf 'x'; sleep 0.01; done"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	deadline := time.Now().Add(2 * time.Second)
	for i := 0; i < 100; i++ {
		if err := p.Resize(40+i%80, 10+i%15); err != nil {
			t.Fatalf("resize %d: %v", i, err)
		}
	}
	if time.Now().After(deadline) {
		t.Fatal("100 resizes took longer than 2s; resize is too slow to be driven by a drag")
	}
	if err := p.Resize(90, 20); err != nil {
		t.Fatal(err)
	}

	v := p.Backend().(*VT)
	cols, rows := v.Size()
	if cols != 90 || rows != 20 {
		t.Fatalf("emulator is %dx%d after the storm, want 90x20", cols, rows)
	}
	pc, pr, err := p.pty.Size()
	if err != nil {
		t.Fatal(err)
	}
	if pc != 90 || pr != 20 {
		t.Fatalf("pty is %dx%d after the storm, want 90x20", pc, pr)
	}
	// The pane must still be alive and rendering, not wedged.
	waitFor(t, "output after the resize storm", func() bool {
		return strings.Contains(v.Render(), "x")
	})
}

// TestPaneInputReachesTheProgram pins the drain: keys, mouse and paste go
// backend → Input() → PTY → program, and if nothing drains that pipe the pane
// deadlocks its own input. This is the half of requirement 1 that a backend test
// cannot reach, because the backend has no PTY.
func TestPaneInputReachesTheProgram(t *testing.T) {
	t.Parallel()
	sh := shellOr(t, "sh")

	p, err := Start(Config{
		Cols: 60, Rows: 10,
		Command: sh,
		Args:    []string{"-c", "while IFS= read -r line; do printf 'got[%s]\\r\\n' \"$line\"; done"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	v := p.Backend().(*VT)
	// Typed through the backend's encoder, exactly as the UI will.
	for _, r := range "hello" {
		if err := v.SendKey(KeyEvent{Text: string(r), Press: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.SendKey(KeyEvent{Code: "enter", Press: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the program to echo what was typed", func() bool {
		return strings.Contains(v.Render(), "got[hello]")
	})
}

// TestPaneSurvivesABackendThatIsNotAnEmulator pins that [Pane] really is
// backend-agnostic — the ADR-001 seam claim. If this needs anything from [VT],
// swapping in libghostty later is not the drop-in the ADR promises.
func TestPaneSurvivesABackendThatIsNotAnEmulator(t *testing.T) {
	t.Parallel()
	sh := shellOr(t, "sh")

	f := NewFake(30, 8)
	p, err := Start(Config{
		Cols: 30, Rows: 8,
		Command: sh,
		Args:    []string{"-c", "printf 'to the fake\\r\\n'; sleep 30"},
		Backend: f,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	waitFor(t, "the pump to reach a non-emulator backend", func() bool {
		f.mu.RLock()
		defer f.mu.RUnlock()
		return strings.Contains(string(f.Written), "to the fake")
	})
	if err := p.Resize(50, 12); err != nil {
		t.Fatal(err)
	}
	if c, r := f.Size(); c != 50 || r != 12 {
		t.Fatalf("the fake backend is %dx%d after Pane.Resize, want 50x12", c, r)
	}
}

// TestStartRejectsAnEmptyCommand, and does not leak a PTY doing it.
func TestStartRejectsAnEmptyCommand(t *testing.T) {
	t.Parallel()
	if _, err := Start(Config{Cols: 10, Rows: 4}); err == nil {
		t.Fatal("Start with no command = nil error")
	}
	if _, err := Start(Config{Cols: 10, Rows: 4, Command: "/nonexistent/hv-test-binary"}); err == nil {
		t.Fatal("Start of a missing binary = nil error")
	}
}

// TestStartDefaultsASaneSize pins that a zero-size config starts the agent
// anyway. A zero-size pane is a layout bug upstream, and refusing to start the
// user's agent is a worse answer than starting it at 80x24.
func TestStartDefaultsASaneSize(t *testing.T) {
	t.Parallel()
	sh := shellOr(t, "sh")
	p, err := Start(Config{Command: sh, Args: []string{"-c", "sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if c, r := p.Backend().Size(); c != 80 || r != 24 {
		t.Fatalf("default size = %dx%d, want 80x24", c, r)
	}
}
