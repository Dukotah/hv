//go:build linux || darwin

package awake

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/platform"
)

// procInhibitor holds the hold in a CHILD PROCESS: systemd-inhibit on Linux,
// caffeinate on macOS, the Windows helper under WSL. All three share one
// problem and one answer.
//
// The problem: if hv is SIGKILLed, the child is orphaned and the hold outlives
// the process that asked for it. An orphaned inhibitor that stops a laptop
// sleeping forever is a worse bug than the one we are fixing, which is why the
// roadmap makes "no orphaned keep-awake" a permanent gate.
//
// The answer, per mechanism, is in [spec.Lifetime]: every child must be bound
// to this process's lifetime by something the kernel cleans up — an inherited
// pipe whose write end dies with us, or -w <our pid>. Release still kills the
// tree; the binding is the backstop for the killed-hv case.
type procInhibitor struct {
	mu   sync.Mutex
	spec spec
	cur  *child
}

// spec describes one child-process mechanism.
type spec struct {
	// Name is the mechanism name for Status.
	Name string
	// Lifetime documents, in one line, what makes the child die with hv even on
	// SIGKILL. Printed by Status when the hold is degraded, and read by tests.
	Lifetime string
	// Build returns the command to run, plus an optional closer that is the
	// kernel-side lifetime binding (the write end of the inherited pipe). Build
	// must not start the process.
	Build func(reason string) (*exec.Cmd, io.Closer, error)
	// StartGrace is how long Acquire waits to see whether the holder survives
	// being started. It exists because exec.Start succeeding proves only that a
	// process was created: `systemd-inhibit` with no systemd to talk to, or a
	// Windows helper that cannot take the execution state, both start fine and
	// exit a few milliseconds later. Without this window Acquire returns nil
	// for a hold that is already gone, which is precisely the lie this package
	// was written to avoid. Zero disables the check (tests).
	StartGrace time.Duration
	// Degrade, when set, wraps a start-time failure into a richer error — the
	// WSL bridge uses it to turn "the helper would not run" into a
	// *DegradedError carrying the limitation and the fix, so `hv keep-awake`
	// exits 3 with instructions rather than 1 with a bare exec error.
	Degrade func(error) error
}

type child struct {
	cmd  *exec.Cmd
	keep io.Closer
	done chan struct{}
	// wait is cmd.Wait's error. Written before done is closed, so it is safe to
	// read after a receive on done.
	wait error
}

// defaultStartGrace is the window Acquire gives a freshly started holder to
// prove it did not die on the spot. Short enough not to matter on a transition
// that happens once per agent run, long enough to catch an immediate exit.
const defaultStartGrace = 200 * time.Millisecond

func newProcInhibitor(s spec) *procInhibitor { return &procInhibitor{spec: s} }

// pipeCloser is the lifetime binding for the mechanisms that use an inherited
// pipe. Closing it closes both ends: the child's dup is what the kernel cleans
// up when hv dies, and closing our read end too means a child that crashed
// does not leave us holding a readable fd forever.
type pipeCloser struct{ r, w *os.File }

func (p pipeCloser) Close() error {
	if p.r != nil {
		p.r.Close()
	}
	if p.w != nil {
		return p.w.Close()
	}
	return nil
}

func (p *procInhibitor) Name() string { return p.spec.Name }

// Acquire starts the holder process. Idempotent: a second call while the child
// is alive is a no-op success.
func (p *procInhibitor) Acquire(reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cur != nil {
		return nil
	}
	cmd, keep, err := p.spec.Build(reason)
	if err != nil {
		return err
	}
	// Own process group, so Release can tear down the whole tree: systemd-inhibit
	// runs an inner command, and killing only the direct child would leave it.
	cmd.SysProcAttr = platform.DetachedSysProcAttr()
	if err := cmd.Start(); err != nil {
		if keep != nil {
			keep.Close()
		}
		return fmt.Errorf("awake: %s: start: %w", p.spec.Name, err)
	}
	c := &child{cmd: cmd, keep: keep, done: make(chan struct{})}
	p.cur = c
	go func() {
		c.wait = cmd.Wait()
		close(c.done)
		// If the child died on its own, we are no longer holding. Say so, so the
		// Manager's next sync re-acquires rather than believing a dead hold.
		p.mu.Lock()
		if p.cur == c {
			p.cur = nil
			if c.keep != nil {
				c.keep.Close()
			}
		}
		p.mu.Unlock()
	}()

	grace := p.spec.StartGrace
	if grace > 0 {
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-c.done:
			// The holder is already gone. Do not report a hold we do not have.
			if p.cur == c {
				p.cur = nil
			}
			if c.keep != nil {
				c.keep.Close()
			}
			err := fmt.Errorf("awake: %s: holder exited immediately after start: %w",
				p.spec.Name, orNoError(c.wait))
			if p.spec.Degrade != nil {
				return p.spec.Degrade(err)
			}
			return err
		case <-t.C:
		}
	}
	return nil
}

// orNoError keeps the %w verb honest for a holder that exited 0: there is no
// error to wrap, but "exited immediately" is still a failure to hold.
func orNoError(err error) error {
	if err == nil {
		return errors.New("exited with status 0")
	}
	return err
}

// Release kills the holder. Idempotent and safe to call twice, and safe when
// never acquired.
func (p *procInhibitor) Release() error {
	p.mu.Lock()
	c := p.cur
	p.cur = nil
	p.mu.Unlock()
	if c == nil {
		return nil
	}
	// Close the lifetime pipe first: a well-behaved helper exits on EOF, which is
	// a cleaner shutdown than a signal and is the same path a killed hv takes.
	if c.keep != nil {
		c.keep.Close()
	}
	if c.cmd.Process != nil {
		_ = platform.KillProcessTree(c.cmd.Process.Pid)
	}
	select {
	case <-c.done:
		return nil
	case <-time.After(2 * time.Second):
	}
	// platform.KillProcessTree signals SIGTERM only. A holder that blocks or
	// ignores it would otherwise be left alive, still holding the inhibitor,
	// after hv believes it released — the roadmap's "no orphaned keep-awake"
	// gate. Escalate.
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		// The reaper goroutine still owns Wait; we just stop waiting on it.
	}
	return nil
}

// current returns the live child under the lock. The reaper goroutine clears
// p.cur when a holder dies on its own, so reading the field directly — as a
// test is tempted to — is a data race that `go test -race` will attribute to
// this package rather than to the test.
func (p *procInhibitor) current() *child {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

// Held reports whether the holder process is alive.
func (p *procInhibitor) Held() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur != nil
}

// lifetime exposes the spec's lifetime note (used by tests and Status text).
func (p *procInhibitor) lifetime() string { return p.spec.Lifetime }
