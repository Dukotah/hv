package session

import (
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// fakeRunner is a pane that owns no PTY and no process: it is the [Runner] half
// of pane.Fake, so the bulk of this suite runs in milliseconds and the few tests
// that really need a child process are explicit about it.
type fakeRunner struct {
	mu      sync.Mutex
	backend pane.PaneBackend // the Mux's output tee
	cols    int
	rows    int
	writes  [][]byte
	resizes [][2]int
	closes  int

	exited   chan struct{}
	exitOnce sync.Once
	exitErr  error
	// exitCode is what ExitCode reports once exited. Separate from exitErr
	// because a test needs to produce a *status* without constructing an
	// *exec.ExitError, which cannot be built by hand.
	exitCode    int
	exitCodeSet bool
}

func (f *fakeRunner) Backend() pane.PaneBackend { return f.backend }

func (f *fakeRunner) Resize(cols, rows int) error {
	f.mu.Lock()
	f.cols, f.rows = cols, rows
	f.resizes = append(f.resizes, [2]int{cols, rows})
	f.mu.Unlock()
	return f.backend.Resize(cols, rows)
}

func (f *fakeRunner) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, append([]byte(nil), b...))
	return len(b), nil
}

func (f *fakeRunner) Close() error {
	f.mu.Lock()
	f.closes++
	f.mu.Unlock()
	return nil
}

func (f *fakeRunner) Exited() <-chan struct{} { return f.exited }

func (f *fakeRunner) ExitErr() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exitErr
}

// ExitCode mirrors *pane.Pane: -1 while running or when the status cannot be
// known, and 0 only for an observed clean exit.
func (f *fakeRunner) ExitCode() int {
	select {
	case <-f.exited:
	default:
		return -1
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exitCodeSet {
		return f.exitCode
	}
	if f.exitErr == nil {
		return 0
	}
	return -1
}

func (f *fakeRunner) Pid() int { return 4242 }

// size is the size the pane's PTY is at.
func (f *fakeRunner) size() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cols, f.rows
}

// emit is program output arriving from the PTY. It goes through the Mux's tee,
// exactly as the real pump does.
func (f *fakeRunner) emit(b []byte) {
	if _, err := f.backend.Write(b); err != nil {
		panic(err)
	}
}

// exit reaps the fake child.
func (f *fakeRunner) exit(err error) {
	f.mu.Lock()
	f.exitErr = err
	f.mu.Unlock()
	f.exitOnce.Do(func() { close(f.exited) })
}

// exitWith reaps the fake child with a status as well as a message, which is
// what a real signalled-or-failed child produces.
func (f *fakeRunner) exitWith(code int, err error) {
	f.mu.Lock()
	f.exitErr = err
	f.exitCode, f.exitCodeSet = code, true
	f.mu.Unlock()
	f.exitOnce.Do(func() { close(f.exited) })
}

func (f *fakeRunner) closeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closes
}

func (f *fakeRunner) writeLog() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.writes...)
}

// fakes records every pane a test's Mux started, in order.
type fakes struct {
	mu  sync.Mutex
	all []*fakeRunner
}

func (fs *fakes) at(i int) *fakeRunner {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if i >= len(fs.all) {
		return nil
	}
	return fs.all[i]
}

func (fs *fakes) len() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return len(fs.all)
}

// newFakeMux returns a Mux whose panes are fakeRunners over pane.Fake.
func newFakeMux(t *testing.T, tune ...func(*Options)) (*Mux, *fakes) {
	t.Helper()
	fs := &fakes{}
	o := Options{
		NewBackend: func(cols, rows, _ int) pane.PaneBackend { return pane.NewFake(cols, rows) },
		Start: func(cfg pane.Config) (Runner, error) {
			fr := &fakeRunner{
				backend: cfg.Backend,
				cols:    cfg.Cols,
				rows:    cfg.Rows,
				exited:  make(chan struct{}),
			}
			fs.mu.Lock()
			fs.all = append(fs.all, fr)
			fs.mu.Unlock()
			return fr, nil
		},
		ExitDrain: 20 * time.Millisecond,
	}
	for _, f := range tune {
		f(&o)
	}
	m := NewWithOptions(o)
	t.Cleanup(func() { _ = m.Close() })
	return m, fs
}

func echoSpec() PaneSpec { return PaneSpec{Command: []string{"agent"}} }

// waitFor polls until cond is true, failing the test on timeout. Used instead of
// a sleep so the suite is neither flaky nor slow.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// waitForGoroutines waits until the goroutine count drops back to at most n.
// Goroutine counting is the only way to prove the per-pane and per-subscriber
// goroutines were released, and polling is what makes it reliable: a goroutine
// that is returning has not necessarily been descheduled yet.
func waitForGoroutines(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		got := runtime.NumGoroutine()
		if got <= n {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("goroutines did not return to %d (still %d)\n%s", n, got, buf)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// drain reads everything currently queued on a subscription.
func drain(ch <-chan Event) []Event {
	var out []Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}
