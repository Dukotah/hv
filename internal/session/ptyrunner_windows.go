//go:build windows

package session

// ptyrunner_windows.go is the Windows [Runner] that owns its ConPTY, so that a
// pane can be FENCED and handed to a successor daemon. It is the Windows
// counterpart of ptyrunner_unix.go and follows the same order of operations;
// the reasoning for the handoff is in handoff.go and, for what is special about
// Windows, in docs/ADR-002-windows-upgrade.md.
//
// # What is different from Unix
//
// There is no exec. The new daemon is a NEW process, so nothing is inherited
// by accident: the old daemon duplicates each pane's handles into the new one
// (internal/daemon's Windows upgrader) and the handoff names them by their
// values THERE. What keeps the agent alive while it changes hands is the
// pseudoconsole's signal pipe: conhost, and the agent with it, lives for as
// long as any process holds it (internal/winconpty measures this). So the pane
// needs, beyond the two data pipes, the three handles behind the HPCON, which
// winconpty.Inspect reads and checks. A pane whose HPCON does not have the
// layout winconpty expects still runs normally; it simply cannot be handed
// over, and the upgrade says so instead of trying.
//
// # The fence
//
// The output pipe is a synchronous anonymous pipe, so there is no read
// deadline to arm. The fence is a flag plus cancellation: set the flag, then
// cancel the pump's in-flight ReadFile (CancelSynchronousIo on its thread, and
// CancelIoEx on the handle) until the pump returns. A cancelled pipe read
// transfers nothing, and a read that completed first is written to the
// emulator before the pump looks at the flag again, so the invariant is the
// Unix one: everything read is in the emulator, everything not read is still
// in the pipe for the successor.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/x/conpty"
	"golang.org/x/sys/windows"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/platform"
	"github.com/Dukotah/hv/internal/winconpty"
)

func handoffSupported() bool { return true }

// closeGrace bounds how long a teardown waits for the child and for each
// goroutine, as on Unix and in pane.Pane.
const closeGrace = 2 * time.Second

var procCancelSynchronousIo = windows.NewLazySystemDLL("kernel32.dll").NewProc("CancelSynchronousIo")

// conptyRunner is a program in a ConPTY whose handles this package owns.
type conptyRunner struct {
	backend pane.PaneBackend

	// cpty is the pseudoconsole this process created, or nil for a pane
	// adopted from a predecessor (which has the handles but no HPCON: that is
	// a pointer into the predecessor's memory).
	cpty *conpty.ConPty
	// in and out are the master ends of the data pipes. For a created pane
	// they belong to cpty and are closed by it; for an adopted pane they are
	// this runner's own.
	in, out windows.Handle
	// con is the pseudoconsole's signal pipe, reference and conhost process.
	// conErr is why they could not be read, which makes the pane impossible
	// to hand over (and changes nothing else).
	con    winconpty.Handles
	conErr error

	proc windows.Handle // the agent's process handle
	pid  int

	pumpMu   sync.Mutex
	pumping  bool
	pumpDone chan struct{}
	fencing  atomic.Bool

	threadMu sync.Mutex
	thread   windows.Handle // the pump's OS thread, while it runs

	// gate, when non-nil, holds an adopted pane's pump until the predecessor
	// has stopped reading. See commitAdoption.
	gate <-chan struct{}

	drainDone chan struct{}

	exited   chan struct{}
	exitErr  error
	exitCode int

	mu       sync.Mutex
	closed   bool
	closeErr error
}

var _ Runner = (*conptyRunner)(nil)
var _ handoffRunner = (*conptyRunner)(nil)

// startPTYRunner starts a program in a ConPTY this package owns.
func startPTYRunner(cfg pane.Config) (Runner, error) {
	if cfg.Command == "" {
		return nil, errors.New("session: start pane: no command")
	}
	cols, rows := cfg.Cols, cfg.Rows
	if cols < 1 {
		cols = DefaultCols
	}
	if rows < 1 {
		rows = DefaultRows
	}
	backend := cfg.Backend
	if backend == nil {
		backend = pane.NewVT(cols, rows, cfg.ScrollbackLines)
	}

	cmd := exec.Command(cfg.Command, cfg.Args...) //nolint:gosec // the command is hv's caller's choice, by design
	if cmd.Err != nil {
		_ = backend.Close()
		return nil, fmt.Errorf("session: start %s: %w", cfg.Command, cmd.Err)
	}
	env := cfg.Env
	if env == nil {
		env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	}
	// A pane must not inherit a handoff in progress; see withoutHandoffEnv.
	env = withoutHandoffEnv(env)

	cpty, err := conpty.New(cols, rows, 0)
	if err != nil {
		_ = backend.Close()
		return nil, fmt.Errorf("session: open conpty: %w", err)
	}
	pid, proc, err := cpty.Spawn(cmd.Path, cmd.Args, &syscall.ProcAttr{Dir: cfg.Dir, Env: env})
	if err != nil {
		_ = cpty.Close()
		_ = backend.Close()
		return nil, fmt.Errorf("session: start %s: %w", cfg.Command, err)
	}

	r := newConptyRunner(backend, windows.Handle(cpty.InPipeWriteFd()), windows.Handle(cpty.OutPipeReadFd()),
		windows.Handle(proc), pid)
	r.cpty = cpty
	r.con, r.conErr = winconpty.Inspect(windows.Handle(cpty.Fd()))
	r.start()
	return r, nil
}

// adoptRunner adopts a pane whose handles a predecessor duplicated into this
// process.
func adoptRunner(backend pane.PaneBackend, hp HandoffPane) (Runner, error) {
	w := hp.Win
	if w == nil {
		return nil, errors.New("carried no conpty handles")
	}
	h := func(v uint64) windows.Handle { return windows.Handle(uintptr(v)) }
	r := newConptyRunner(backend, h(w.In), h(w.Out), h(w.Process), hp.PID)
	r.con = winconpty.Handles{Signal: h(w.Signal), Reference: h(w.Reference), Conhost: h(w.Conhost)}
	// A handle value that is not open here means the handoff was not prepared
	// for this process, whatever it claimed. Checking the process handle is
	// enough to catch that: it is the one the rest of the runner leans on.
	if pid, err := windows.GetProcessId(r.proc); err != nil || int(pid) != hp.PID {
		return nil, fmt.Errorf("process handle %#x is not pid %d here (%v)", w.Process, hp.PID, err)
	}
	r.gate = adoptGate
	r.start()
	return r, nil
}

func newConptyRunner(backend pane.PaneBackend, in, out, proc windows.Handle, pid int) *conptyRunner {
	return &conptyRunner{
		backend:   backend,
		in:        in,
		out:       out,
		proc:      proc,
		pid:       pid,
		pumpDone:  make(chan struct{}),
		drainDone: make(chan struct{}),
		exited:    make(chan struct{}),
		exitCode:  -1,
	}
}

// withoutHandoffEnv strips the handoff variables from an environment, so a
// `hv daemon` started inside a pane never believes it was handed one.
func withoutHandoffEnv(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case HandoffPipeEnv, HandoffPIDEnv, HandoffFDEnv:
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (r *conptyRunner) start() {
	r.pumpMu.Lock()
	r.pumping = true
	done := r.pumpDone
	r.pumpMu.Unlock()
	go r.pump(done, r.gate)
	go r.drain()
	go r.reap()
}

// pump copies the program's output into the emulator until the pipe breaks,
// the runner is fenced, or the read is cancelled.
//
// It runs on a locked OS thread so the fence can cancel its synchronous read
// with CancelSynchronousIo, which needs the thread.
func (r *conptyRunner) pump(done chan struct{}, gate <-chan struct{}) {
	defer close(done)
	if gate != nil {
		<-gate
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if th, err := windows.OpenThread(windows.THREAD_TERMINATE, false, windows.GetCurrentThreadId()); err == nil {
		r.threadMu.Lock()
		r.thread = th
		r.threadMu.Unlock()
		defer func() {
			r.threadMu.Lock()
			r.thread = 0
			r.threadMu.Unlock()
			_ = windows.CloseHandle(th)
		}()
	}
	buf := make([]byte, 32*1024)
	for !r.fencing.Load() {
		var n uint32
		err := windows.ReadFile(r.out, buf, &n, nil)
		if n > 0 {
			_, _ = r.backend.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// cancelPump cancels the pump's in-flight read, if it has one.
func (r *conptyRunner) cancelPump() {
	r.threadMu.Lock()
	if r.thread != 0 {
		_, _, _ = procCancelSynchronousIo.Call(uintptr(r.thread))
	}
	r.threadMu.Unlock()
	_ = windows.CancelIoEx(r.out, nil)
}

type handleWriter windows.Handle

func (w handleWriter) Write(b []byte) (int, error) {
	var n uint32
	err := windows.WriteFile(windows.Handle(w), b, &n, nil)
	return int(n), err
}

func (r *conptyRunner) drain() {
	defer close(r.drainDone)
	_, _ = io.Copy(handleWriter(r.in), r.backend.Input())
}

func (r *conptyRunner) reap() {
	defer close(r.exited)
	ev, err := windows.WaitForSingleObject(r.proc, windows.INFINITE)
	if err != nil || ev != windows.WAIT_OBJECT_0 {
		r.exitErr = fmt.Errorf("wait for pane %d: %v", r.pid, err)
		return
	}
	var code uint32
	if err := windows.GetExitCodeProcess(r.proc, &code); err != nil {
		r.exitErr = fmt.Errorf("pane %d: exit status unknown: %w", r.pid, err)
		return
	}
	r.exitCode = int(code)
	switch {
	case code == 0:
	case code >= 0xC0000000:
		// An NTSTATUS, as a crashed or interrupted Windows program reports.
		// Hex is the form anybody can look up.
		r.exitErr = fmt.Errorf("exit status 0x%08X", code)
	default:
		r.exitErr = errors.New("exit status " + strconv.FormatUint(uint64(code), 10))
	}
}

// Backend implements [Runner].
func (r *conptyRunner) Backend() pane.PaneBackend { return r.backend }

// Pid implements [Runner].
func (r *conptyRunner) Pid() int { return r.pid }

// Exited implements [Runner].
func (r *conptyRunner) Exited() <-chan struct{} { return r.exited }

// ExitErr implements [Runner].
func (r *conptyRunner) ExitErr() error {
	select {
	case <-r.exited:
		return r.exitErr
	default:
		return nil
	}
}

// ExitCode implements [Runner].
func (r *conptyRunner) ExitCode() int {
	select {
	case <-r.exited:
		return r.exitCode
	default:
		return -1
	}
}

// Write implements [Runner].
func (r *conptyRunner) Write(b []byte) (int, error) {
	n, err := handleWriter(r.in).Write(b)
	if err != nil {
		return n, fmt.Errorf("session: write conpty: %w", err)
	}
	return n, nil
}

// Resize implements [Runner]: emulator FIRST, then the console, for the reason
// ptyrunner_unix.go gives.
func (r *conptyRunner) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 {
		return fmt.Errorf("session: resize to %dx%d: size must be positive", cols, rows)
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return errors.New("session: resize: pane is closed")
	}
	if err := r.backend.Resize(cols, rows); err != nil {
		return err
	}
	if r.cpty != nil {
		return r.cpty.Resize(cols, rows)
	}
	// Adopted: no HPCON here, so write what ResizePseudoConsole would.
	return winconpty.Resize(r.con.Signal, cols, rows)
}

// Close implements [Runner]: kill the tree, wait for it, close the console
// (which ends conhost and so the pump's read), close the backend, then
// confirm the goroutines returned.
func (r *conptyRunner) Close() error {
	r.mu.Lock()
	if r.closed {
		err := r.closeErr
		r.mu.Unlock()
		return err
	}
	r.closed = true
	r.mu.Unlock()

	var errs []error
	if err := r.killAndWait(); err != nil {
		errs = append(errs, err)
	}
	if r.cpty != nil {
		if err := r.cpty.Close(); err != nil {
			errs = append(errs, fmt.Errorf("session: close conpty: %w", err))
		}
	} else {
		// Closing the signal pipe is what ClosePseudoConsole does to conhost.
		_ = windows.CloseHandle(r.con.Signal)
		_ = windows.CloseHandle(r.con.Reference)
	}
	if err := r.backend.Close(); err != nil {
		errs = append(errs, fmt.Errorf("session: close backend: %w", err))
	}

	r.pumpMu.Lock()
	pumpDone, pumping := r.pumpDone, r.pumping
	r.pumpMu.Unlock()
	if pumping {
		select {
		case <-pumpDone:
		case <-time.After(closeGrace):
			// conhost has not let go of the pipe. Cancel rather than leak.
			r.fencing.Store(true)
			r.cancelPump()
			select {
			case <-pumpDone:
			case <-time.After(closeGrace):
				errs = append(errs, errors.New("session: pane output pump goroutine did not exit"))
			}
		}
	}
	if r.cpty == nil {
		_ = windows.CloseHandle(r.in)
		_ = windows.CloseHandle(r.out)
		_ = windows.CloseHandle(r.con.Conhost)
	}
	select {
	case <-r.drainDone:
	case <-time.After(closeGrace):
		errs = append(errs, errors.New("session: pane input drain goroutine did not exit"))
	}
	_ = windows.CloseHandle(r.proc)

	r.mu.Lock()
	r.closeErr = errors.Join(errs...)
	err := r.closeErr
	r.mu.Unlock()
	return err
}

func (r *conptyRunner) killAndWait() error {
	select {
	case <-r.exited:
		return nil
	default:
	}
	killErr := platform.KillProcessTree(r.pid)
	select {
	case <-r.exited:
		return nil
	case <-time.After(closeGrace):
	}
	_ = windows.TerminateProcess(r.proc, 1)
	select {
	case <-r.exited:
		return nil
	case <-time.After(closeGrace):
	}
	if killErr != nil {
		return fmt.Errorf("session: pane child %d did not exit (kill tree: %w)", r.pid, killErr)
	}
	return fmt.Errorf("session: pane child %d did not exit", r.pid)
}

// ---------------------------------------------------------------------------
// The handoff fence
// ---------------------------------------------------------------------------

// quiesce stops the pane consuming output and does not return until that is a
// fact. See this file's header for why cancellation loses nothing.
func (r *conptyRunner) quiesce() error {
	r.pumpMu.Lock()
	defer r.pumpMu.Unlock()
	if !r.pumping {
		return nil
	}
	if r.conErr != nil {
		// Checked before fencing, so a pane that cannot be handed over is
		// never disturbed by the attempt.
		return fmt.Errorf("its pseudoconsole cannot be handed over: %w", r.conErr)
	}
	r.fencing.Store(true)
	deadline := time.After(closeGrace)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	r.cancelPump()
	for {
		select {
		case <-r.pumpDone:
			r.pumping = false
			return nil
		case <-tick.C:
			r.cancelPump()
		case <-deadline:
			// No fence, so no safe snapshot. Put things back and refuse.
			r.fencing.Store(false)
			return errors.New("session: fence pane output: the output pump did not stop")
		}
	}
}

// resume restarts a fenced pump, for an abandoned handoff.
func (r *conptyRunner) resume() error {
	r.pumpMu.Lock()
	defer r.pumpMu.Unlock()
	if r.pumping {
		return nil
	}
	r.fencing.Store(false)
	r.pumpDone = make(chan struct{})
	r.pumping = true
	go r.pump(r.pumpDone, nil)
	return nil
}

// describeHandoff records this pane's handles as values in THIS process. The
// Windows upgrader duplicates each one into the successor and rewrites them;
// nothing is made inheritable, so there is nothing to undo.
func (r *conptyRunner) describeHandoff(hp *HandoffPane) ([]*os.File, error) {
	if r.conErr != nil {
		return nil, fmt.Errorf("its pseudoconsole cannot be handed over: %w", r.conErr)
	}
	u := func(h windows.Handle) uint64 { return uint64(h) }
	hp.Win = &WinPane{
		In: u(r.in), Out: u(r.out),
		Signal: u(r.con.Signal), Reference: u(r.con.Reference), Conhost: u(r.con.Conhost),
		Process: u(r.proc),
	}
	return nil, nil
}

func (r *conptyRunner) undoHandoff() {}
