package pane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/charmbracelet/x/xpty"
)

// Pane is a running program in a PTY, rendered by a [PaneBackend].
//
// [PaneBackend] is explicit that a backend owns no PTY, no process and no
// goroutine; this is the thing that owns all three. The split is the ADR-001
// seam doing its job: swapping x/vt for libghostty replaces [VT] and leaves
// every line of this file alone, because nothing here knows what an escape
// sequence is.
//
// A Pane runs exactly two goroutines for its whole life:
//
//	PTY ──read──▶ pump ──Write──▶ backend        (the program's output)
//	PTY ◀─write── drain ◀─Input── backend        (keys, mouse, paste, DA/DSR)
//
// The drain is not optional and not an optimisation. x/vt writes input into an
// unbuffered pipe, so a pane that stops draining deadlocks its own input — and
// because x/vt answers in-band resize (DEC 2048) from inside Resize while
// holding its lock, a pane that stops draining can deadlock its own output too.
// That is why the drain starts in [Start] and not on first use.
type Pane struct {
	backend PaneBackend
	pty     xpty.Pty
	cmd     *exec.Cmd

	// pumpDone and drainDone close when those goroutines return. Close waits on
	// both: a multiplexer that leaks one goroutine per closed pane dies after a
	// day of agent work, so "it will exit eventually" is not good enough and
	// TestPaneDoesNotLeakGoroutines holds this to it.
	pumpDone  chan struct{}
	drainDone chan struct{}

	// exited closes when the child has been reaped and exitErr is readable.
	exited  chan struct{}
	exitErr error

	mu       sync.Mutex
	closed   bool
	closeErr error
}

// Config describes a pane to start.
type Config struct {
	// Cols and Rows are the initial size. Both default to a sane terminal size
	// rather than erroring, because a zero-size pane is a layout bug upstream
	// and refusing to start the agent is a worse answer than starting it at 80x24.
	Cols, Rows int

	// Command and Args are the program to run. Command is required.
	Command string
	Args    []string

	// Dir is the working directory; empty means the parent's.
	Dir string

	// Env is the child's environment. When nil, the parent's environment plus
	// TERM and COLORTERM is used — a coding agent that is told TERM=dumb
	// renders a different (worse) UI, so hv states the terminal it is rather
	// than inheriting whatever started hv.
	Env []string

	// ScrollbackLines bounds the live scrollback ring; <= 0 uses x/vt's default
	// of 10k lines.
	ScrollbackLines int

	// Backend, when non-nil, is used instead of a new [VT]. This is how a test
	// substitutes [Fake], and how libghostty would be substituted later. The
	// Pane takes ownership and Closes it.
	Backend PaneBackend
}

// Start opens a PTY, starts the command in it, and begins pumping.
//
// On Windows the PTY is a ConPTY and on everything else a /dev/ptmx pair; xpty
// picks, and nothing below this line cares which.
func Start(cfg Config) (*Pane, error) {
	if cfg.Command == "" {
		return nil, errors.New("pane: start: no command")
	}
	cols, rows := cfg.Cols, cfg.Rows
	if cols < 1 {
		cols = 80
	}
	if rows < 1 {
		rows = 24
	}

	pty, err := xpty.NewPty(cols, rows)
	if err != nil {
		return nil, fmt.Errorf("pane: open pty: %w", err)
	}

	backend := cfg.Backend
	if backend == nil {
		backend = NewVT(cols, rows, cfg.ScrollbackLines)
	}

	cmd := exec.Command(cfg.Command, cfg.Args...) //nolint:gosec // the command is hv's caller's choice, by design
	cmd.Dir = cfg.Dir
	if cfg.Env != nil {
		cmd.Env = cfg.Env
	} else {
		cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	}
	// xpty wires stdio to the slave but sets no SysProcAttr, so without this the
	// child shares hv's session and has no controlling terminal — which means
	// TIOCSWINSZ on the master delivers SIGWINCH to nobody and every resize is
	// silently dropped. Phase 2b's whole resize deliverable depends on this line.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = paneSysProcAttr()
	}

	if err := pty.Start(cmd); err != nil {
		_ = pty.Close()
		_ = backend.Close()
		return nil, fmt.Errorf("pane: start %s: %w", cfg.Command, err)
	}

	p := &Pane{
		backend:   backend,
		pty:       pty,
		cmd:       cmd,
		pumpDone:  make(chan struct{}),
		drainDone: make(chan struct{}),
		exited:    make(chan struct{}),
	}

	go p.pump()
	go p.drain()
	go p.reap()
	return p, nil
}

// pump copies the program's output into the emulator.
//
// Read errors are the normal way this ends, not a failure: on Unix the master
// returns EIO once the slave's last holder exits, and on Windows the ConPTY
// read returns when the pipe closes. Reporting that as a pane error would make
// every clean exit look like a crash.
func (p *Pane) pump() {
	defer close(p.pumpDone)
	_, _ = io.Copy(p.backend, p.pty)
}

// drain copies the backend's input side to the PTY. See the [Pane] comment for
// why this runs for the pane's whole life.
func (p *Pane) drain() {
	defer close(p.drainDone)
	_, _ = io.Copy(p.pty, p.backend.Input())
}

// reap waits for the child.
//
// xpty.WaitProcess exists because cmd.Wait does not work with ConPTY (the Go
// runtime mishandles ConPTY processes), so this must not be cmd.Wait even
// though cmd.Wait is what it falls back to off Windows.
func (p *Pane) reap() {
	p.exitErr = describeExit(xpty.WaitProcess(context.Background(), p.cmd))
	close(p.exited)
}

// exitError is an *exec.ExitError with a better sentence. It unwraps to the
// original, so [Pane.ExitCode] still reads the real status through errors.As.
type exitError struct {
	*exec.ExitError
	text string
}

func (e *exitError) Error() string { return e.text }
func (e *exitError) Unwrap() error { return e.ExitError }

// ntStatusNames decodes the Windows exit statuses a coding agent actually dies
// with. A ConPTY child that crashes or is interrupted does not exit 1: its
// status is an NTSTATUS such as 0xC000013A, which as a decimal ("exit status
// 3221225786") tells nobody anything.
var ntStatusNames = map[uint32]string{
	0xC000013A: "STATUS_CONTROL_C_EXIT: interrupted by ctrl-c or a closed console",
	0xC0000005: "STATUS_ACCESS_VIOLATION: crashed",
	0xC00000FD: "STATUS_STACK_OVERFLOW: crashed",
	0xC0000409: "STATUS_STACK_BUFFER_OVERRUN: crashed (fail-fast)",
	0xC0000374: "STATUS_HEAP_CORRUPTION: crashed",
	0xC0000017: "STATUS_NO_MEMORY: out of memory",
	0xC0000142: "STATUS_DLL_INIT_FAILED: could not start",
	0xC0000135: "STATUS_DLL_NOT_FOUND: could not start",
	0x40010004: "DBG_TERMINATE_PROCESS: terminated",
}

// describeExit keeps a wait error as it is, except for a Windows NTSTATUS exit,
// which it spells in hex with its name. Statuses at or above 0x40000000 are
// never ordinary exit codes (a POSIX status is 0..255), so this cannot change
// how any Unix exit reads. The code itself is unchanged: only the sentence is.
func describeExit(err error) error {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	text, ok := ntStatusText(ee.ExitCode())
	if !ok {
		return err
	}
	return &exitError{ExitError: ee, text: text}
}

// ntStatusText is describeExit's decision, as a pure function of the status.
func ntStatusText(status int) (string, bool) {
	s := int64(status)
	if s < 0x40000000 || s > 0xFFFFFFFF {
		return "", false
	}
	code := uint32(s) //nolint:gosec // range-checked above
	text := fmt.Sprintf("exit status 0x%08X", code)
	if name, ok := ntStatusNames[code]; ok {
		text += " (" + name + ")"
	}
	return text, true
}

// Backend returns the pane's backend, for paint and snapshot.
func (p *Pane) Backend() PaneBackend { return p.backend }

// Pid returns the child's process id, or 0 before it started.
func (p *Pane) Pid() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// Exited returns a channel closed once the child has been reaped.
func (p *Pane) Exited() <-chan struct{} { return p.exited }

// ExitCode returns the child's exit status, or -1 if it is not known yet or
// cannot be known.
//
// It exists separately from [Pane.ExitErr] because an error string is for a
// human and a status is for a program: "exit status 1" and "signal: killed"
// read identically to a caller that only wants to know whether the agent
// finished its work or crashed. -1 rather than 0 for unknown, because 0 means
// success and guessing success is the one wrong answer.
func (p *Pane) ExitCode() int {
	select {
	case <-p.exited:
	default:
		return -1
	}
	if p.exitErr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(p.exitErr, &ee) {
		// ExitCode() is -1 when the process was signalled, which is honest:
		// there is no status, and ExitErr carries the signal name.
		return ee.ExitCode()
	}
	// Any other error (the wait itself failed) is not a status at all.
	return -1
}

// ExitErr returns the child's exit error. It is only meaningful after [Pane.Exited]
// is closed; nil means the program exited successfully.
func (p *Pane) ExitErr() error {
	select {
	case <-p.exited:
		return p.exitErr
	default:
		return nil
	}
}

// Resize resizes the emulator and the PTY, in that order.
//
// The order is the whole point of this method and it is not interchangeable.
// Resizing the PTY raises SIGWINCH, and an agent TUI answers SIGWINCH by
// repainting its entire frame immediately. If the PTY went first, that repaint
// would arrive at an emulator still holding the old geometry, and every row past
// the old width would be truncated into a corrupt grid that nothing repaints
// again — the agent already sent its only full frame. Growing the emulator first
// means the worst case is a frame painted into a grid that is briefly larger
// than the program thinks it is, which the next repaint fixes.
//
// Resize is safe to call concurrently with output: the emulator serialises it
// against the pump, and the grid is only ever one of the two sizes.
func (p *Pane) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 {
		return fmt.Errorf("pane: resize to %dx%d: size must be positive", cols, rows)
	}
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if err := p.backend.Resize(cols, rows); err != nil {
		return err
	}
	if err := p.pty.Resize(cols, rows); err != nil {
		return fmt.Errorf("pane: resize pty: %w", err)
	}
	return nil
}

// Write sends bytes straight to the PTY, bypassing the backend's encoder.
//
// This is for callers that already have the bytes a program wants — Phase 3's
// respond/queue when it holds a recorded sequence, and tests. Keys, mouse events
// and paste go through the backend instead, so that the emulator does the
// encoding and the bracketed-paste gate stays on one path.
func (p *Pane) Write(b []byte) (int, error) {
	n, err := p.pty.Write(b)
	if err != nil {
		return n, fmt.Errorf("pane: write pty: %w", err)
	}
	return n, nil
}

// closeGrace bounds how long Close waits for each goroutine and for the child.
//
// Close must not hang a session teardown on a program that ignores SIGTERM, and
// it must not return while a goroutine is still running either. The grace period
// is the compromise: kill, wait a moment, and if the PTY read still has not
// returned, say so in the error rather than block or lie.
const closeGrace = 2 * time.Second

// Close tears the pane down: child, PTY, backend, goroutines.
//
// Idempotent, as the contract requires, and it does not leak: Close returns only
// once both goroutines have returned, or with an error naming the one that did
// not. The order is deliberate.
//
//  1. Kill the whole process tree, not the child. A coding agent is a node
//     process that spawns its own tool subprocesses; signalling only the direct
//     child orphans the rest, which is the bug internal/platform exists for.
//  2. Wait for the child to be reaped, so step 3 does not race a live writer.
//  3. Close the PTY. With the child dead, the master read returns at once; doing
//     this before the kill can block in Close on a file with a read in flight.
//  4. Close the backend, which EOFs its input pipe and releases the drain.
func (p *Pane) Close() error {
	p.mu.Lock()
	if p.closed {
		err := p.closeErr
		p.mu.Unlock()
		return err
	}
	p.closed = true
	p.mu.Unlock()

	var errs []error

	// A kill error only matters if the child is still alive afterwards. The
	// program exiting on its own is the common case — an agent that finished, a
	// shell the user typed `exit` into — and then there is nothing to signal and
	// ESRCH is the correct answer, not a teardown failure to report.
	if err := p.killAndWait(); err != nil {
		errs = append(errs, err)
	}

	if err := p.pty.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		errs = append(errs, fmt.Errorf("pane: close pty: %w", err))
	}
	if err := p.backend.Close(); err != nil {
		errs = append(errs, fmt.Errorf("pane: close backend: %w", err))
	}

	for _, g := range []struct {
		name string
		ch   chan struct{}
	}{{"pump", p.pumpDone}, {"input drain", p.drainDone}} {
		select {
		case <-g.ch:
		case <-time.After(closeGrace):
			errs = append(errs, fmt.Errorf("pane: %s goroutine did not exit", g.name))
		}
	}

	p.mu.Lock()
	p.closeErr = errors.Join(errs...)
	err := p.closeErr
	p.mu.Unlock()
	return err
}

// killTree terminates the pane's child and every descendant.
//
// It is internal/platform's helper, not a bare Process.Kill, for the reason that
// package's doc comment gives: `claude` is a node process that spawns a node
// process tree plus tool subprocesses, and signalling the direct child leaves
// the rest running in the pane's worktree. On POSIX this signals the process
// group Setsid created; on Windows it walks the tree with taskkill /T.
//
// killPaneTree, not platform.KillProcessTree directly: see process_unix.go for
// the guard that stands between a pane teardown and hv's own process group.
func killTree(pid int) error { return killPaneTree(pid) }

// killAndWait ends the child, escalating if it has to, and reports only a child
// that is still alive at the end.
func (p *Pane) killAndWait() error {
	select {
	case <-p.exited:
		return nil // already gone
	default:
	}

	pid := p.Pid()
	if pid <= 0 {
		return nil
	}
	killErr := killTree(pid)
	select {
	case <-p.exited:
		return nil
	case <-time.After(closeGrace):
	}

	// The tree ignored SIGTERM, or the signal never landed. Escalate past it;
	// closing the PTY afterwards is what actually unblocks the pump either way.
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.exited:
		return nil
	case <-time.After(closeGrace):
	}
	if killErr != nil {
		return fmt.Errorf("pane: child %d did not exit (kill tree: %w)", pid, killErr)
	}
	return fmt.Errorf("pane: child %d did not exit", pid)
}
