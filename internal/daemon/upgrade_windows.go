//go:build windows

package daemon

// upgrade_windows.go is the predecessor's side of a Windows upgrade. Windows
// has no execve, so the new code runs in a NEW process: this daemon starts it,
// duplicates every pane's ConPTY handles into it, hands it the panes, and exits
// only once it has said it adopted all of them. The agents never stop: a
// pseudoconsole lives for as long as any process holds its signal pipe, and
// both daemons hold it throughout (internal/winconpty proves that part; the
// design is docs/ADR-002-windows-upgrade.md).
//
// The successor's side, and the wire protocol between the two, are in
// internal/session's handoff_windows.go.
//
// # Every failure is an abort
//
// Until the successor answers 'A', this daemon still owns every pane and has
// changed nothing it cannot undo: its pumps are fenced, not closed, and the
// handles it gave away are duplicates. So any failure before that point —
// the successor not starting, refusing, dying or going quiet — ends the same
// way: kill the successor (which closes its duplicates and nothing else),
// resume the pumps, keep serving. That is the [Upgrader] contract, and the same
// promise the Unix upgrader keeps when its exec fails.
//
// The one window that is not covered is the successor dying AFTER 'G', when
// this daemon has already let go: its agents then end with it, exactly as they
// would with a crashed daemon today. It never leaves an orphan, because a
// pseudoconsole whose last signal-pipe holder is gone takes its agent down.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Dukotah/hv/internal/session"
)

// upgradeStartsNewProcess is true: the panes go to a new daemon process.
const upgradeStartsNewProcess = true

// handoffAckTimeout bounds how long this daemon waits for the successor to
// start, adopt and answer. It is long because a cold binary on a loaded
// machine is slow to start, and a false timeout costs only a refused upgrade.
var handoffAckTimeout = 60 * time.Second

func newUpgrader(cfg UpgradeConfig) Upgrader {
	if cfg.Exit == nil {
		cfg.Exit = os.Exit
	}
	return &successorUpgrader{cfg: cfg}
}

type successorUpgrader struct{ cfg UpgradeConfig }

func (u *successorUpgrader) Supported() (bool, string) {
	if u.cfg.Source == nil {
		return false, ErrNoUpgrader.Error() +
			": it has no session manager to hand panes from, so there is nothing to carry across a restart"
	}
	return true, ""
}

// Upgrade hands the panes to a successor and exits. On success it does not
// return; every error return means the panes are still served here.
func (u *successorUpgrader) Upgrade(context.Context) error {
	if ok, why := u.Supported(); !ok {
		return fmt.Errorf("%w: %s", ErrUpgradeUnsupported, why)
	}
	exe := u.cfg.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return fmt.Errorf("daemon: upgrade: cannot find my own binary: %w", err)
		}
	}
	if _, err := os.Stat(exe); err != nil {
		return fmt.Errorf("daemon: upgrade: %s is not runnable: %w", exe, err)
	}
	argv := u.cfg.Args
	if len(argv) == 0 {
		argv = os.Args
	}
	env := u.cfg.Env
	if len(env) == 0 {
		env = os.Environ()
	}

	succ, err := startSuccessor(exe, argv, env)
	if err != nil {
		return fmt.Errorf("daemon: upgrade: %w", err)
	}
	defer succ.release()

	h, _, err := u.cfg.Source.PrepareHandoff()
	if err != nil {
		succ.kill()
		return fmt.Errorf("daemon: upgrade: %w", err)
	}
	// From here the panes are fenced: every way out either exits or aborts.
	abort := func(cause error) error {
		succ.kill()
		if aerr := u.cfg.Source.AbortHandoff(); aerr != nil {
			return fmt.Errorf("%w (and restoring the panes afterwards failed: %v)", cause, aerr)
		}
		return cause
	}

	h.Successor = succ.pid
	for si := range h.Sessions {
		for pi := range h.Sessions[si].Panes {
			p := &h.Sessions[si].Panes[pi]
			if p.Win == nil {
				continue
			}
			if err := succ.give(p.Win); err != nil {
				return abort(fmt.Errorf("daemon: upgrade: pane %s: %w", p.ID, err))
			}
		}
	}
	blob, err := session.EncodeHandoff(h)
	if err != nil {
		return abort(fmt.Errorf("daemon: upgrade: %w", err))
	}
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], uint32(len(blob))) //nolint:gosec // bounded by MaxHandoffBytes on read
	if err := succ.send(append(n[:], blob...)); err != nil {
		return abort(fmt.Errorf("daemon: upgrade: hand over: %w", err))
	}

	answer, err := succ.await(handoffAckTimeout)
	if err != nil {
		return abort(fmt.Errorf("daemon: upgrade: the new daemon (pid %d) %w", succ.pid, err))
	}
	if answer != session.HandoffAdopted {
		return abort(fmt.Errorf("daemon: upgrade: the new daemon (pid %d) refused the panes; its log says why", succ.pid))
	}
	if err := succ.send([]byte{session.HandoffGo}); err != nil {
		return abort(fmt.Errorf("daemon: upgrade: the new daemon (pid %d) went away before taking over: %w", succ.pid, err))
	}
	// Let go. No deferred cleanup may run: it would close the Mux, which
	// kills the agents the successor now owns.
	u.cfg.Exit(0)
	return errors.New("daemon: upgrade: exit returned") // an injected Exit only
}

// successor is the new daemon process while it is being handed the panes.
type successor struct {
	cmd  *exec.Cmd
	pid  int
	proc windows.Handle // PROCESS_DUP_HANDLE | SYNCHRONIZE | PROCESS_TERMINATE
	to   windows.Handle // write end: handoff, then 'G'
	from windows.Handle // read end: 'A' or 'N'
}

// startSuccessor starts the new daemon with the two protocol pipes and
// nothing else inherited. The panes' handles are NOT inherited: they are
// duplicated into it afterwards, by value, so the handoff can name them.
func startSuccessor(exe string, argv, env []string) (*successor, error) {
	var toR, toW, fromR, fromW windows.Handle
	if err := windows.CreatePipe(&toR, &toW, nil, 0); err != nil {
		return nil, fmt.Errorf("handoff pipe: %w", err)
	}
	if err := windows.CreatePipe(&fromR, &fromW, nil, 0); err != nil {
		_ = windows.CloseHandle(toR)
		_ = windows.CloseHandle(toW)
		return nil, fmt.Errorf("handoff pipe: %w", err)
	}
	closeAll := func(hs ...windows.Handle) {
		for _, h := range hs {
			_ = windows.CloseHandle(h)
		}
	}
	// Inheritable copies of the successor's ends only, for the lifetime of
	// the CreateProcess call.
	self := windows.CurrentProcess()
	var childR, childW windows.Handle
	if err := windows.DuplicateHandle(self, toR, self, &childR, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		closeAll(toR, toW, fromR, fromW)
		return nil, fmt.Errorf("handoff pipe: %w", err)
	}
	if err := windows.DuplicateHandle(self, fromW, self, &childW, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		closeAll(toR, toW, fromR, fromW, childR)
		return nil, fmt.Errorf("handoff pipe: %w", err)
	}
	closeAll(toR, fromW)

	env = append(stripHandoffEnv(env),
		session.HandoffPipeEnv+"="+strconv.FormatUint(uint64(childR), 10)+","+strconv.FormatUint(uint64(childW), 10),
		session.HandoffPIDEnv+"="+strconv.Itoa(os.Getpid()),
	)
	cmd := exec.Command(exe, argv[1:]...) //nolint:gosec // this binary, at this path; see daemonUpgrade
	cmd.Env = env
	// The daemon's log is its stderr; the successor carries on writing to it.
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(childR), syscall.Handle(childW)},
		// As cmd/hv starts a daemon: no console to die with, no ctrl-c from
		// one, no window.
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS | windows.CREATE_NO_WINDOW,
	}
	err := cmd.Start()
	closeAll(childR, childW)
	if err != nil {
		closeAll(toW, fromR)
		return nil, fmt.Errorf("start the new daemon: %w", err)
	}
	s := &successor{cmd: cmd, pid: cmd.Process.Pid, to: toW, from: fromR}
	s.proc, err = windows.OpenProcess(windows.PROCESS_DUP_HANDLE|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE,
		false, uint32(s.pid)) //nolint:gosec // a pid
	if err != nil {
		s.kill()
		s.release()
		return nil, fmt.Errorf("open the new daemon (pid %d): %w", s.pid, err)
	}
	return s, nil
}

// give duplicates a pane's handles into the successor and rewrites them as
// values there. On error some may already be duplicated; killing the
// successor closes them.
func (s *successor) give(w *session.WinPane) error {
	self := windows.CurrentProcess()
	for _, v := range []*uint64{&w.In, &w.Out, &w.Signal, &w.Reference, &w.Conhost, &w.Process} {
		var out windows.Handle
		if err := windows.DuplicateHandle(self, windows.Handle(uintptr(*v)), s.proc, &out, 0, false,
			windows.DUPLICATE_SAME_ACCESS); err != nil {
			return fmt.Errorf("duplicate a handle into the new daemon: %w", err)
		}
		*v = uint64(out)
	}
	return nil
}

func (s *successor) send(b []byte) error {
	for len(b) > 0 {
		var n uint32
		if err := windows.WriteFile(s.to, b, &n, nil); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// await reads the successor's one-byte answer. Killing the successor is what
// unblocks the read on a timeout; the caller's abort does that.
func (s *successor) await(budget time.Duration) (byte, error) {
	got := make(chan byte, 1)
	fail := make(chan error, 1)
	go func() {
		var b [1]byte
		var n uint32
		err := windows.ReadFile(s.from, b[:], &n, nil)
		switch {
		case err != nil:
			fail <- fmt.Errorf("exited before answering: %w", err)
		case n != 1:
			fail <- fmt.Errorf("closed the handoff pipe without answering: %w", io.ErrUnexpectedEOF)
		default:
			got <- b[0]
		}
	}()
	select {
	case b := <-got:
		return b, nil
	case err := <-fail:
		return 0, err
	case <-time.After(budget):
		return 0, fmt.Errorf("did not answer within %s", budget)
	}
}

// kill ends the successor and waits for it, so every handle it was given is
// closed before this daemon resumes its panes.
func (s *successor) kill() {
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_, _ = s.cmd.Process.Wait()
	}
}

// release closes this side's handles. On success the process exits first and
// this never runs, which is fine: exiting closes them.
func (s *successor) release() {
	for _, h := range []windows.Handle{s.to, s.from, s.proc} {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
	}
	s.to, s.from, s.proc = 0, 0, 0
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Release()
	}
}

// stripHandoffEnv removes handoff variables already in the environment, so a
// chain of upgrades cannot pass a stale handle along.
func stripHandoffEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case session.HandoffPipeEnv, session.HandoffPIDEnv, session.HandoffFDEnv:
			continue
		}
		out = append(out, kv)
	}
	return out
}
