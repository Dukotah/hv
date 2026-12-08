//go:build linux || darwin

package awake

import (
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// pipeSpec builds a harmless holder process — `cat` reading an inherited pipe —
// with exactly the lifetime binding the real systemd-inhibit and wsl-bridge
// specs use. It touches no power state whatsoever; the point is to prove the
// process plumbing, not to inhibit anything.
func pipeSpec(t *testing.T, bin string, args ...string) spec {
	t.Helper()
	path, err := exec.LookPath(bin)
	if err != nil {
		t.Skipf("%s not available: %v", bin, err)
	}
	return spec{
		Name:     "test-" + bin,
		Lifetime: "inherited pipe",
		Build: func(reason string) (*exec.Cmd, io.Closer, error) {
			r, w, err := os.Pipe()
			if err != nil {
				return nil, nil, err
			}
			cmd := exec.Command(path, args...)
			cmd.Stdin = r
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
			return cmd, pipeCloser{r: r, w: w}, nil
		},
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestProcInhibitorAcquireReleaseIsIdempotent(t *testing.T) {
	p := newProcInhibitor(pipeSpec(t, "cat"))
	t.Cleanup(func() { _ = p.Release() })

	if p.Held() {
		t.Fatal("held before Acquire")
	}
	if err := p.Release(); err != nil {
		t.Fatalf("Release before Acquire: %v", err)
	}
	if err := p.Acquire("because"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !p.Held() {
		t.Fatal("not held after Acquire")
	}
	pid := p.current().cmd.Process.Pid
	if err := p.Acquire("again"); err != nil {
		t.Fatalf("idempotent Acquire: %v", err)
	}
	if p.current().cmd.Process.Pid != pid {
		t.Fatal("a second Acquire started a second holder process")
	}
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if p.Held() {
		t.Fatal("held after Release")
	}
	if err := p.Release(); err != nil {
		t.Fatalf("double Release: %v", err)
	}
	if p.Name() != "test-cat" || p.lifetime() == "" {
		t.Fatalf("Name=%q lifetime=%q", p.Name(), p.lifetime())
	}
}

// TestProcInhibitorNoticesAHolderThatDied matters because the Manager drives the
// mechanism towards Held(): if a dead child still reported held, hv would show a
// hold it does not have and would never re-acquire.
func TestProcInhibitorNoticesAHolderThatDied(t *testing.T) {
	p := newProcInhibitor(pipeSpec(t, "true"))
	t.Cleanup(func() { _ = p.Release() })
	if err := p.Acquire("because"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	waitFor(t, "the holder's death to clear Held", func() bool { return !p.Held() })
	// And a later Acquire starts a fresh holder rather than believing the old one.
	if err := p.Acquire("again"); err != nil {
		t.Fatalf("re-Acquire: %v", err)
	}
}

func TestProcInhibitorBuildErrorIsReturned(t *testing.T) {
	want := WSLDegradedError()
	p := newProcInhibitor(spec{
		Name: "broken",
		Build: func(string) (*exec.Cmd, io.Closer, error) {
			return nil, nil, want
		},
	})
	err := p.Acquire("because")
	if err == nil {
		t.Fatal("Acquire claimed success with a failing Build")
	}
	if d, ok := Degraded(err); !ok || d != want {
		t.Fatalf("error = %v, want the build's own *DegradedError", err)
	}
	if p.Held() {
		t.Fatal("held after a failed Acquire")
	}
}
