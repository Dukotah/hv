//go:build !windows

package session

// ptyrunner_unix.go is a [Runner] that owns its PTY master, so that the pane
// behind it can be FENCED and then handed to a new process image. See
// handoff.go for the fence and why it has to exist.
//
// # Why this is not *pane.Pane
//
// It does the same job and deliberately follows the same order of operations
// (emulator before PTY on resize; process group before PTY before backend on
// close; a drain that runs for the pane's whole life because x/vt writes input
// into an unbuffered pipe). It exists anyway because a handoff needs two things
// *pane.Pane does not expose and cannot be asked for from outside its package:
//
//  1. the PTY master itself, to pass to the new image, and
//  2. a way to stop the output pump WITHOUT killing the child, so the snapshot
//     can be taken at a point where no bytes are in flight.
//
// pane.Pane's pump is an io.Copy over a private *os.File. The only thing that
// ends it is a read error, and the only thing that causes a read error is
// closing the PTY, which kills the pane. So a pane started by pane.Start can be
// snapshotted but not fenced, and a handoff without a fence silently loses the
// last frame before the upgrade.
//
// If pane ever grows `Master() *os.File` plus a pump pause, this file should be
// deleted and session should go back to one pane implementation. Until then the
// duplication is the honest cost of the seam, and the two must be kept in step:
// the ordering comments in pane/process.go are the specification for the
// ordering here.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/unix"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/platform"
)

// handoffSupported reports whether this platform can hand panes to a new
// process image at all.
func handoffSupported() bool { return true }

// closeGrace bounds how long a teardown waits for the child and for each
// goroutine. Same bargain as pane.Pane's: kill, wait a moment, and report the
// goroutine that did not return rather than blocking a session teardown on a
// program that ignores SIGTERM.
const closeGrace = 2 * time.Second

// ptyRunner is a program in a PTY whose master this package owns.
type ptyRunner struct {
	backend pane.PaneBackend
	master  *os.File
	// slave is held open for the pane's life, as xpty does for *pane.Pane: with
	// the slave closed here, a child that closes its own stdio would take the
	// PTY down with it and the pane would look like a crash.
	slave *os.File

	pid int

	// pumpMu guards the pump's lifecycle. quiesce/resume are the only things
	// that restart a pump, and they must not interleave.
	pumpMu   sync.Mutex
	pumping  bool
	pumpDone chan struct{}

	drainDone chan struct{}

	exited   chan struct{}
	exitErr  error
	exitCode int

	mu       sync.Mutex
	closed   bool
	closeErr error
}

var _ Runner = (*ptyRunner)(nil)
var _ handoffRunner = (*ptyRunner)(nil)

// withoutHandoffEnv strips the handoff variables from an environment. It lives
// here, with its only caller, because Windows has no handoff to strip.
func withoutHandoffEnv(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, HandoffFDEnv+"=") || strings.HasPrefix(kv, HandoffPIDEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// startPTYRunner starts a program in a PTY this package owns. It is the Start
// used by [NewDaemonManager]; [Options].Start still defaults to pane.Start, so
// nothing that does not need a handoff changes behaviour.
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
	pty, err := xpty.NewUnixPty(cols, rows)
	if err != nil {
		return nil, fmt.Errorf("session: open pty: %w", err)
	}
	backend := cfg.Backend
	if backend == nil {
		backend = pane.NewVT(cols, rows, cfg.ScrollbackLines)
	}

	cmd := exec.Command(cfg.Command, cfg.Args...) //nolint:gosec // the command is hv's caller's choice, by design
	cmd.Dir = cfg.Dir
	if cfg.Env != nil {
		cmd.Env = cfg.Env
	} else {
		cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	}
	// A pane's child must not inherit the handoff: the fd is unlinked and
	// close-on-exec is cleared on it only for the instant of the daemon's own
	// exec, but the environment variable would otherwise survive into every
	// agent and make a stray `hv daemon` started from inside a pane try to
	// adopt fds it does not have.
	cmd.Env = withoutHandoffEnv(cmd.Env)
	// Setsid + Setctty, for the reason pane/process_unix.go gives: without a
	// session and a controlling terminal, TIOCSWINSZ on the master signals
	// SIGWINCH to nobody and every resize is silently dropped. Ctty indexes the
	// CHILD's descriptors, and xpty puts the slave on its stdin.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	if err := pty.Start(cmd); err != nil {
		_ = pty.Close()
		_ = backend.Close()
		return nil, fmt.Errorf("session: start %s: %w", cfg.Command, err)
	}

	// Re-own the master through a pollable duplicate. This is not tidying: see
	// pollableDup. The fence this whole file exists for does not work on the
	// descriptor xpty hands back, and it is better to find that out here, while
	// starting the pane, than during an upgrade.
	master, err := pollableDup(pty.Master(), "hv-pty-master")
	if err != nil {
		_ = pty.Close()
		_ = backend.Close()
		return nil, fmt.Errorf("session: start %s: %w", cfg.Command, err)
	}
	// The original master is closed and the slave kept: a PTY survives while
	// any descriptor onto it is open, and the slave is held for the pane's life
	// so that a child closing its own stdio does not look like a crash.
	_ = pty.Master().Close()

	r := newPTYRunner(backend, master, pty.Slave(), cmd.Process.Pid)
	// A freshly forked child is reaped through os/exec, which the runtime needs
	// in order to release its own bookkeeping for the process it started. Only
	// an ADOPTED child, which this image never forked, is reaped with wait4.
	go r.reap(func() error { return cmd.Wait() })
	r.start()
	return r, nil
}

// adoptPTYRunner rebuilds a runner around a PTY master and a child this process
// already has, inherited across an exec.
func adoptPTYRunner(backend pane.PaneBackend, masterFD, slaveFD, pid int) (Runner, error) {
	master, err := adoptFile(masterFD, "hv-pty-master")
	if err != nil {
		return nil, fmt.Errorf("session: adopt pty master fd %d: %w", masterFD, err)
	}
	var slave *os.File
	if slaveFD > 0 {
		// A slave that cannot be adopted is survivable: the pane works, it
		// merely dies when the child closes its stdio. Losing the master is not.
		slave, _ = adoptFile(slaveFD, "hv-pty-slave")
	}
	r := newPTYRunner(backend, master, slave, pid)
	go r.reap(func() error { return waitAdopted(pid, &r.exitCode) })
	r.start()
	return r, nil
}

// pollableDup returns a duplicate of f that the runtime polls, and which can
// therefore be fenced with a read deadline.
//
// It exists because of a trap that is invisible until the first upgrade.
// github.com/creack/pty opens /dev/ptmx and then calls (*os.File).Fd() on it to
// run the TIOCGPTN ioctl — and Fd() puts the file into BLOCKING mode. A
// blocking os.File still ACCEPTS SetReadDeadline without error, because the
// descriptor is registered with the poller; its reads simply bypass the poller
// and park in syscall.Read, where no deadline can reach them. So the fence
// would appear to arm and then never fire, and PrepareHandoff would time out
// (or, with a less careful implementation, snapshot a pane that was still
// consuming). A fresh descriptor with O_NONBLOCK set before os.NewFile is
// polled properly.
//
// F_DUPFD_CLOEXEC rather than dup(2): dup clears close-on-exec on the new
// descriptor, and a master that is inheritable outside a handoff leaks one
// pane's terminal into every agent started afterwards.
func pollableDup(f *os.File, name string) (*os.File, error) {
	sc, err := f.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("duplicate pty master: %w", err)
	}
	var (
		dup  int
		derr error
	)
	if cerr := sc.Control(func(fd uintptr) {
		dup, derr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0)
	}); cerr != nil {
		return nil, fmt.Errorf("duplicate pty master: %w", cerr)
	}
	if derr != nil {
		return nil, fmt.Errorf("duplicate pty master: %w", derr)
	}
	out, err := adoptFile(dup, name)
	if err != nil {
		_ = syscall.Close(dup)
		return nil, err
	}
	return out, nil
}

// adoptFile wraps an inherited descriptor.
//
// The SetNonblock is not decoration. os.NewFile only registers a descriptor
// with the runtime poller when it already carries O_NONBLOCK, and a file that
// is not in the poller rejects SetReadDeadline — which is exactly the fence
// quiesce depends on. Without this line the FIRST handoff would work and every
// one after it would fail to fence, which is the kind of bug that only shows up
// on the second upgrade. TestAdoptedMasterCanStillBeFenced holds this.
func adoptFile(fd int, name string) (*os.File, error) {
	if fd <= 2 {
		return nil, fmt.Errorf("fd %d is standard i/o, not an inherited pty", fd)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
		return nil, fmt.Errorf("fd %d is not open: %w", fd, err)
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("fd %d: set nonblocking: %w", fd, err)
	}
	f := os.NewFile(uintptr(fd), name)
	if f == nil {
		return nil, fmt.Errorf("fd %d: not a file", fd)
	}
	if err := f.SetReadDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("fd %d: cannot be fenced for a later handoff: %w", fd, err)
	}
	return f, nil
}

func newPTYRunner(backend pane.PaneBackend, master, slave *os.File, pid int) *ptyRunner {
	return &ptyRunner{
		backend:   backend,
		master:    master,
		slave:     slave,
		pid:       pid,
		pumpDone:  make(chan struct{}),
		drainDone: make(chan struct{}),
		exited:    make(chan struct{}),
		exitCode:  -1,
	}
}

// start launches the pump and the drain. The drain is not optional and not an
// optimisation: x/vt writes input into an unbuffered pipe, so a pane that stops
// draining deadlocks its own input, and because x/vt answers in-band resize
// from inside Resize while holding its lock, its own output too.
func (r *ptyRunner) start() {
	r.pumpMu.Lock()
	r.pumping = true
	done := r.pumpDone
	r.pumpMu.Unlock()
	go r.pump(done)
	go r.drain()
}

// pump copies the program's output into the emulator.
//
// It returns on ANY read error, which is the normal way it ends three different
// ways: EIO when the slave's last holder exits, ErrClosed on teardown, and
// ErrDeadlineExceeded when quiesce fences it. In every case the invariant that
// matters holds on return — every byte it read has been written to the emulator.
func (r *ptyRunner) pump(done chan struct{}) {
	defer close(done)
	buf := make([]byte, 32*1024)
	for {
		n, err := r.master.Read(buf)
		if n > 0 {
			_, _ = r.backend.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (r *ptyRunner) drain() {
	defer close(r.drainDone)
	_, _ = io.Copy(r.master, r.backend.Input())
}

func (r *ptyRunner) reap(wait func() error) {
	r.exitErr = wait()
	if r.exitCode == -1 {
		r.exitCode = exitCodeOf(r.exitErr)
	}
	close(r.exited)
}

// exitCodeOf maps a wait error to a status, with -1 for "there is no status".
// -1 rather than 0 for unknown, because 0 means success and guessing success is
// the one wrong answer.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// waitAdopted reaps a child this image inherited but did not fork.
//
// os/exec cannot be used: there is no *exec.Cmd for a process we did not start,
// and os.Process.Wait on one is not the same thing as reaping it. wait4 is, and
// an inherited child IS our child, so the kernel will give us its status.
//
// ECHILD is the interesting case and it is not an error: it means the PREVIOUS
// image had already reaped this child in the moment between the handoff being
// prepared and the exec landing. The pane really is dead, we simply cannot say
// how it died, and reporting that honestly (-1, "status unknown") is the only
// answer that does not invent a success.
func waitAdopted(pid int, code *int) error {
	var ws syscall.WaitStatus
	for {
		_, err := syscall.Wait4(pid, &ws, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.ECHILD) {
			*code = -1
			return fmt.Errorf("pane %d was reaped by the previous process image; exit status unknown", pid)
		}
		if err != nil {
			*code = -1
			return fmt.Errorf("wait for pane %d: %w", pid, err)
		}
		switch {
		case ws.Exited():
			*code = ws.ExitStatus()
			if *code == 0 {
				return nil
			}
			return fmt.Errorf("exit status %d", *code)
		case ws.Signaled():
			*code = -1
			return fmt.Errorf("signal: %s", ws.Signal())
		default:
			// Stopped or continued: not an exit. Keep waiting.
			continue
		}
	}
}

// Backend implements [Runner].
func (r *ptyRunner) Backend() pane.PaneBackend { return r.backend }

// Pid implements [Runner].
func (r *ptyRunner) Pid() int { return r.pid }

// Exited implements [Runner].
func (r *ptyRunner) Exited() <-chan struct{} { return r.exited }

// ExitErr implements [Runner].
func (r *ptyRunner) ExitErr() error {
	select {
	case <-r.exited:
		return r.exitErr
	default:
		return nil
	}
}

// ExitCode implements [Runner].
func (r *ptyRunner) ExitCode() int {
	select {
	case <-r.exited:
		return r.exitCode
	default:
		return -1
	}
}

// Write implements [Runner].
func (r *ptyRunner) Write(b []byte) (int, error) {
	n, err := r.master.Write(b)
	if err != nil {
		return n, fmt.Errorf("session: write pty: %w", err)
	}
	return n, nil
}

// Resize implements [Runner]: emulator FIRST, then the PTY.
//
// The order is pane.Pane's and it is not interchangeable. Resizing the PTY
// raises SIGWINCH and an agent TUI answers it by repainting its whole frame at
// once; if the PTY went first that frame would arrive at an emulator still
// holding the old geometry and every row past the old width would be truncated
// into a grid nothing repaints again.
func (r *ptyRunner) Resize(cols, rows int) error {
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
	return r.setWinsize(cols, rows)
}

func (r *ptyRunner) setWinsize(cols, rows int) error {
	sc, err := r.master.SyscallConn()
	if err != nil {
		return fmt.Errorf("session: resize pty: %w", err)
	}
	var ioctlErr error
	if cerr := sc.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{
			Row: uint16(rows), Col: uint16(cols), //nolint:gosec // bounded by the layout
		})
	}); cerr != nil {
		return fmt.Errorf("session: resize pty: %w", cerr)
	}
	if ioctlErr != nil {
		return fmt.Errorf("session: resize pty: %w", ioctlErr)
	}
	return nil
}

// Close implements [Runner]. Order: kill the whole process tree, wait for it,
// close the PTY, close the backend (which EOFs the input pipe and releases the
// drain), then confirm both goroutines returned.
func (r *ptyRunner) Close() error {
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
	// The pump may be fenced, in which case clearing the deadline lets the
	// close below end it the ordinary way rather than leaving it parked.
	_ = r.master.SetReadDeadline(time.Time{})
	if err := r.master.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		errs = append(errs, fmt.Errorf("session: close pty master: %w", err))
	}
	if r.slave != nil {
		if err := r.slave.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			errs = append(errs, fmt.Errorf("session: close pty slave: %w", err))
		}
	}
	if err := r.backend.Close(); err != nil {
		errs = append(errs, fmt.Errorf("session: close backend: %w", err))
	}

	r.pumpMu.Lock()
	pumpDone := r.pumpDone
	pumping := r.pumping
	r.pumpMu.Unlock()
	waits := []struct {
		name string
		ch   chan struct{}
	}{{"input drain", r.drainDone}}
	if pumping {
		waits = append(waits, struct {
			name string
			ch   chan struct{}
		}{"output pump", pumpDone})
	}
	for _, g := range waits {
		select {
		case <-g.ch:
		case <-time.After(closeGrace):
			errs = append(errs, fmt.Errorf("session: pane %s goroutine did not exit", g.name))
		}
	}

	r.mu.Lock()
	r.closeErr = errors.Join(errs...)
	err := r.closeErr
	r.mu.Unlock()
	return err
}

func (r *ptyRunner) killAndWait() error {
	select {
	case <-r.exited:
		return nil
	default:
	}
	if r.pid <= 0 {
		return nil
	}
	killErr := killPaneTree(r.pid)
	select {
	case <-r.exited:
		return nil
	case <-time.After(closeGrace):
	}
	_ = syscall.Kill(r.pid, syscall.SIGKILL)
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

// killPaneTree signals the child and its descendants, and REFUSES to signal a
// process group this pane does not own.
//
// This is pane/process_unix.go's guard, for the same reason: an agent is a node
// process that spawns a tree, so the group is the right target — but if the
// child is not its group's leader (Setctty failed, the slave was not a tty),
// then its group is hv's own, and a group kill would take down the daemon, its
// parent shell and, under `go test`, the developer's session.
func killPaneTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return nil // already gone
	}
	if pgid != pid {
		return syscall.Kill(pid, syscall.SIGTERM)
	}
	return platform.KillProcessTree(pid)
}

// ---------------------------------------------------------------------------
// The handoff fence
// ---------------------------------------------------------------------------

// quiesce stops the pane consuming PTY bytes, and does not return until that is
// a FACT rather than a request.
//
// It arms a read deadline in the past, which makes the in-flight or next
// master.Read fail with os.ErrDeadlineExceeded, and then waits for the pump
// goroutine to return. On return:
//
//   - every byte the pump ever read is in the emulator, so a snapshot taken now
//     contains all of them, and
//   - every byte the program has written since is untouched in the kernel's PTY
//     buffer, which an exec does not disturb, so the new image reads it once.
//
// Both halves are needed. Taking the snapshot while the pump still runs loses
// whatever it reads between the snapshot and the exec; draining the PTY to
// "quiet" instead of fencing it is not a thing a terminal can be asked to be.
func (r *ptyRunner) quiesce() error {
	r.pumpMu.Lock()
	defer r.pumpMu.Unlock()
	if !r.pumping {
		return nil
	}
	if err := r.master.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		return fmt.Errorf("session: fence pane output: %w", err)
	}
	select {
	case <-r.pumpDone:
	case <-time.After(closeGrace):
		// The pump did not come back, so there is no fence and no safe
		// snapshot. Refusing is the only honest answer: the alternative is a
		// handoff that drops whatever it reads next.
		_ = r.master.SetReadDeadline(time.Time{})
		return errors.New("session: fence pane output: the output pump did not stop")
	}
	r.pumping = false
	// The deadline is cleared immediately: it is process-local state that the
	// new image would not see anyway, and leaving it armed would break the
	// abort path, where this same pump is restarted.
	if err := r.master.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("session: fence pane output: clear deadline: %w", err)
	}
	return nil
}

// resume restarts a fenced pump. It is the abort path: an exec that fails must
// leave a daemon that is still working, not one with silent panes.
func (r *ptyRunner) resume() error {
	r.pumpMu.Lock()
	defer r.pumpMu.Unlock()
	if r.pumping {
		return nil
	}
	select {
	case <-r.exited:
		// The child died while fenced. Its last bytes are already in the
		// emulator and there is nothing left to read; restarting the pump would
		// spin on EIO.
		return nil
	default:
	}
	if err := r.master.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("session: resume pane output: %w", err)
	}
	r.pumpDone = make(chan struct{})
	r.pumping = true
	go r.pump(r.pumpDone)
	return nil
}

// handoffFiles returns the descriptors a new image must inherit: the master
// first, then the slave when this pane still holds one.
func (r *ptyRunner) handoffFiles() []*os.File {
	if r.slave == nil {
		return []*os.File{r.master}
	}
	return []*os.File{r.master, r.slave}
}

// describeHandoff clears close-on-exec on the master (and slave) and records
// the descriptor numbers they will have in the new image.
func (r *ptyRunner) describeHandoff(hp *HandoffPane) ([]*os.File, error) {
	fs := r.handoffFiles()
	for i, f := range fs {
		num, err := inheritable(f)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			hp.MasterFD = num
		} else {
			hp.SlaveFD = num
		}
	}
	return fs, nil
}

// undoHandoff puts close-on-exec back. Restoring a flag that was never cleared
// is harmless, which is what makes it safe without a describe.
func (r *ptyRunner) undoHandoff() {
	for _, f := range r.handoffFiles() {
		restoreCloexec(f)
	}
}

// receiveHandoff is how a Unix image finds its handoff: through the inherited
// descriptor named in the environment.
func receiveHandoff() (*Handoff, error) { return handoffFromEnv() }

// commitAdoption has nothing to do on Unix: the exec has already happened, and
// there is no predecessor left to tell.
func commitAdoption(*Handoff, AdoptReport, error) error { return nil }

// adoptRunner adopts a pane from its inherited PTY descriptors.
func adoptRunner(backend pane.PaneBackend, hp HandoffPane) (Runner, error) {
	if hp.MasterFD <= 0 {
		return nil, errors.New("carried no pty descriptor")
	}
	return adoptPTYRunner(backend, hp.MasterFD, hp.SlaveFD, hp.PID)
}

// ---------------------------------------------------------------------------
// Descriptor plumbing
// ---------------------------------------------------------------------------

// inheritable clears FD_CLOEXEC on f and reports the descriptor number it will
// be at in the new image.
//
// It goes through SyscallConn().Control and NOT through f.Fd(). Fd() puts the
// file back into blocking mode and takes it out of the runtime poller, which
// would silently destroy the ability to SetReadDeadline on it — the very fence
// a second handoff needs. Control touches neither.
func inheritable(f *os.File) (int, error) {
	sc, err := f.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("session: handoff: %w", err)
	}
	var (
		num     int
		fcntErr error
	)
	if cerr := sc.Control(func(fd uintptr) {
		num = int(fd)
		flags, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
		if err != nil {
			fcntErr = err
			return
		}
		if _, err := unix.FcntlInt(fd, unix.F_SETFD, flags&^unix.FD_CLOEXEC); err != nil {
			fcntErr = err
		}
	}); cerr != nil {
		return 0, fmt.Errorf("session: handoff: %w", cerr)
	}
	if fcntErr != nil {
		return 0, fmt.Errorf("session: handoff: clear close-on-exec: %w", fcntErr)
	}
	return num, nil
}

// restoreCloexec puts FD_CLOEXEC back. The abort path MUST call it: a daemon
// left with inheritable PTY masters leaks every pane's terminal into the next
// agent it starts.
func restoreCloexec(f *os.File) {
	sc, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = sc.Control(func(fd uintptr) {
		if flags, err := unix.FcntlInt(fd, unix.F_GETFD, 0); err == nil {
			_, _ = unix.FcntlInt(fd, unix.F_SETFD, flags|unix.FD_CLOEXEC)
		}
	})
}
