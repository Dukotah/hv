package session

// handoff_mux.go is the [Mux] side of the handoff: preparing one, abandoning
// one, and adopting one. handoff.go holds the format and the reasoning.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/hv/layout"
	"github.com/Dukotah/hv/internal/hv/pane"
)

// Environment variables that carry a handoff across the exec.
//
// The fd, not the content: a handoff holds every pane's grid, and the file it
// travels in is unlinked before the exec so it never appears in the filesystem
// namespace and dies with the descriptor. The pid is a guard — see
// [ErrHandoffForeign].
const (
	HandoffFDEnv  = "HV_HANDOFF_FD"
	HandoffPIDEnv = "HV_HANDOFF_PID"
)

// handoffRunner is a [Runner] that owns its PTY and can therefore be fenced and
// passed to a new process image. The methods are unexported because only this
// package can implement one: a handoff is not an extension point, it is an
// invariant about who holds the descriptor.
type handoffRunner interface {
	Runner
	// quiesce stops the pane consuming PTY bytes and does not return until
	// that is true. Everything consumed is in the emulator; everything else is
	// still in the kernel buffer for the next image.
	quiesce() error
	// resume restarts a fenced pump, for an abandoned handoff.
	resume() error
	// handoffFiles are the descriptors the new image must inherit.
	handoffFiles() []*os.File
}

// NewDaemonManager returns the Manager `hv daemon` should use, and adopts a
// handoff when this process image was exec'd by one.
//
// It differs from [New] in exactly one way: its panes' PTYs are owned by this
// package, so they can be fenced and handed on. That is not the default for
// [New] because an in-process console has nothing to hand panes to and
// *pane.Pane is the better-tested implementation for everything else.
//
// The error is NOT fatal and the returned Mux is always usable. A refused
// handoff — a newer format, a foreign pid, an unreadable descriptor — means the
// daemon starts with no sessions, which loses the agents; the caller must log
// the error loudly, because "the daemon restarted clean" and "your agents
// survived" are the two different things a user needs told apart.
func NewDaemonManager() (*Mux, AdoptReport, error) {
	m := NewWithOptions(Options{Start: startPTYRunner})
	h, err := handoffFromEnv()
	if err != nil {
		if errors.Is(err, ErrNoHandoff) {
			return m, AdoptReport{}, nil
		}
		return m, AdoptReport{}, err
	}
	rep, err := m.Adopt(h)
	return m, rep, err
}

// handoffFromEnv reads the handoff this image was exec'd with, if any.
//
// It unsets both variables FIRST, before anything can fail. They must not
// survive into a pane's environment: an agent that inherited HV_HANDOFF_FD
// would pass it to anything it spawned, and a `hv daemon` started from inside a
// pane would try to adopt descriptors it does not have. The pid guard would
// catch that, but not leaking it is better than relying on the guard.
func handoffFromEnv() (*Handoff, error) {
	fdStr, ok := os.LookupEnv(HandoffFDEnv)
	pidStr := os.Getenv(HandoffPIDEnv)
	_ = os.Unsetenv(HandoffFDEnv)
	_ = os.Unsetenv(HandoffPIDEnv)
	if !ok || fdStr == "" {
		return nil, ErrNoHandoff
	}
	fd, err := strconv.Atoi(fdStr)
	if err != nil || fd <= 2 {
		return nil, fmt.Errorf("session: %s=%q is not an inherited descriptor", HandoffFDEnv, fdStr)
	}
	f := os.NewFile(uintptr(fd), "hv-handoff")
	if f == nil {
		return nil, fmt.Errorf("session: %s=%d is not open", HandoffFDEnv, fd)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("session: rewind handoff: %w", err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("session: read handoff: %w", err)
	}
	h, err := DecodeHandoff(b)
	if err != nil {
		return nil, err
	}
	// The pid guard runs after the version check, because a handoff we do not
	// understand is a worse problem than one that is not ours and should be
	// reported as the version problem it is.
	if want := strconv.Itoa(h.PID); pidStr != want || h.PID != os.Getpid() {
		return nil, fmt.Errorf("%w: prepared in %d, running as %d", ErrHandoffForeign, h.PID, os.Getpid())
	}
	return h, nil
}

// withoutHandoffEnv strips the handoff variables from an environment.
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

// ---------------------------------------------------------------------------
// Preparing
// ---------------------------------------------------------------------------

// PrepareHandoff fences every pane, snapshots them, makes their descriptors
// inheritable, and returns the handoff plus the files that must stay open until
// the exec.
//
// After it returns successfully the Manager is QUIESCED: no pane is consuming
// PTY output and no new pane can be started ([ErrHandoffInProgress]). The caller
// has exactly two ways out and must take one of them:
//
//   - exec, which never returns, or
//   - [Mux.AbortHandoff], which restarts the pumps and puts close-on-exec back.
//
// Leaving it in this state is a daemon whose agents have stopped rendering and
// whose PTY masters are inheritable by the next process it starts.
//
// The returned files are the caller's to keep alive; dropping them before the
// exec lets the garbage collector close the descriptors the handoff names.
func (m *Mux) PrepareHandoff() (*Handoff, []*os.File, error) {
	if !handoffSupported() {
		return nil, nil, ErrHandoffUnsupportedPlatform
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, ErrClosed
	}
	if m.handoff {
		m.mu.Unlock()
		return nil, nil, ErrHandoffInProgress
	}
	m.handoff = true
	all := make([]*sess, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	nextSess := m.nextSess
	m.mu.Unlock()

	h := &Handoff{Version: HandoffVersion, PID: os.Getpid(), Written: time.Now(), NextSession: nextSess}
	var files []*os.File

	fail := func(err error) (*Handoff, []*os.File, error) {
		_ = m.AbortHandoff()
		return nil, nil, err
	}

	for _, s := range all {
		// The pane set and the layout are read under the session lock; the
		// fencing below is not, because quiesce waits on a goroutine and
		// mux.go's lock contract forbids blocking work under sess.mu.
		s.mu.Lock()
		if s.killed {
			s.mu.Unlock()
			continue
		}
		doc, err := s.set.Encode()
		if err != nil {
			s.mu.Unlock()
			return fail(fmt.Errorf("session: handoff: encode layout of %s: %w", s.id, err))
		}
		hs := HandoffSession{
			ID: s.id, Name: s.name, Created: s.created,
			BaseCols: s.baseCols, BaseRows: s.baseRows,
			NextPane: s.nextPane, Layout: doc,
		}
		order := s.set.Panes()
		states := make([]*paneState, 0, len(order))
		for _, id := range order {
			if ps, ok := s.panes[id]; ok {
				states = append(states, ps)
			}
		}
		s.mu.Unlock()

		for _, ps := range states {
			hp, fs, err := m.preparePane(s, ps)
			if err != nil {
				return fail(err)
			}
			files = append(files, fs...)
			hs.Panes = append(hs.Panes, hp)
		}
		h.Sessions = append(h.Sessions, hs)
	}
	return h, files, nil
}

// preparePane fences one pane and describes it.
func (m *Mux) preparePane(s *sess, ps *paneState) (HandoffPane, []*os.File, error) {
	s.mu.Lock()
	hp := HandoffPane{
		ID: ps.id, Command: append([]string(nil), ps.command...), Dir: ps.dir,
		Cols: ps.cols, Rows: ps.rows, ScrollbackLines: ps.scroll,
		PID: ps.runner.Pid(), Exited: ps.exited, ExitErr: ps.exitErr,
		ExitCode: ps.exitCodeOrUnknown(),
	}
	if t, ok := ps.backend.(interface{ Title() string }); ok {
		hp.Title = t.Title()
	}
	final := ps.final
	exited := ps.exited
	s.mu.Unlock()

	if exited {
		// A dead pane has no PTY to pass and no pump to fence. Its grid is the
		// snapshot taken when it died, which is the whole reason it is carried
		// rather than dropped: the user still needs to read why it died.
		hp.Snapshot = final
		return hp, nil, nil
	}

	hr, ok := ps.runner.(handoffRunner)
	if !ok {
		return HandoffPane{}, nil, fmt.Errorf("%w: pane %s (%T)", ErrNotHandoffCapable, ps.id, ps.runner)
	}
	// Fence BEFORE the snapshot. See handoff.go: this ordering is the whole
	// reason output is neither lost nor duplicated across the exec.
	if err := hr.quiesce(); err != nil {
		return HandoffPane{}, nil, fmt.Errorf("session: handoff: pane %s: %w", ps.id, err)
	}
	snap, err := encodeSnapshot(ps.backend, 0)
	if err != nil {
		// A pane whose grid cannot be encoded is still worth handing over: the
		// process is what matters and the new image repaints from the program.
		snap = nil
	}
	hp.Snapshot = snap

	fs := hr.handoffFiles()
	for i, f := range fs {
		num, err := inheritable(f)
		if err != nil {
			return HandoffPane{}, nil, fmt.Errorf("session: handoff: pane %s: %w", ps.id, err)
		}
		if i == 0 {
			hp.MasterFD = num
		} else {
			hp.SlaveFD = num
		}
	}
	return hp, fs, nil
}

// AbortHandoff undoes [Mux.PrepareHandoff]: close-on-exec goes back on every
// descriptor and every fenced pump restarts.
//
// It is the reason PrepareHandoff is safe to attempt. An exec that fails — a
// missing binary, a permissions change, a full process table — leaves a daemon
// that is still serving its panes rather than a daemon full of silent agents.
// It is idempotent, so a caller may call it on every error path.
func (m *Mux) AbortHandoff() error {
	m.mu.Lock()
	if !m.handoff {
		m.mu.Unlock()
		return nil
	}
	m.handoff = false
	all := make([]*sess, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()

	var errs []error
	for _, s := range all {
		s.mu.Lock()
		states := make([]*paneState, 0, len(s.panes))
		for _, ps := range s.panes {
			states = append(states, ps)
		}
		s.mu.Unlock()
		for _, ps := range states {
			hr, ok := ps.runner.(handoffRunner)
			if !ok {
				continue
			}
			for _, f := range hr.handoffFiles() {
				restoreCloexec(f)
			}
			if err := hr.resume(); err != nil {
				errs = append(errs, fmt.Errorf("session: abort handoff: pane %s: %w", ps.id, err))
			}
		}
	}
	return errors.Join(errs...)
}

// HandoffPending reports whether a handoff is prepared and not yet resolved.
func (m *Mux) HandoffPending() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.handoff
}

// ---------------------------------------------------------------------------
// Adopting
// ---------------------------------------------------------------------------

// Adopt rebuilds this Mux's sessions from a handoff.
//
// It is called on an EMPTY Mux in a process image that inherited the
// descriptors the handoff names. A per-pane failure degrades that pane and is
// recorded in the report; it does not abandon the rest, because the cost of
// refusing the whole handoff is every other agent in it.
func (m *Mux) Adopt(h *Handoff) (AdoptReport, error) {
	rep := AdoptReport{}
	if h == nil {
		return rep, ErrNoHandoff
	}
	if h.Version != HandoffVersion {
		return rep, fmt.Errorf("%w: got %d, understand %d", ErrHandoffVersion, h.Version, HandoffVersion)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return rep, ErrClosed
	}
	if len(m.sessions) != 0 {
		m.mu.Unlock()
		return rep, errors.New("session: adopt: this manager already owns sessions")
	}
	if h.NextSession > m.nextSess {
		m.nextSess = h.NextSession
	}
	m.mu.Unlock()

	rep.Adopted = true
	rep.Gap = time.Since(h.Written)
	for _, hs := range h.Sessions {
		set, err := layout.Decode(hs.Layout)
		if err != nil {
			rep.Problems = append(rep.Problems,
				fmt.Sprintf("session %s: layout refused, %d pane(s) lost: %v", hs.ID, len(hs.Panes), err))
			continue
		}
		s := &sess{
			mux: m, id: hs.ID, name: hs.Name, created: hs.Created,
			set: set, panes: make(map[PaneID]*paneState), clients: make(map[string]viewport),
			baseCols: max(1, hs.BaseCols), baseRows: max(1, hs.BaseRows),
			subs: make(map[uint64]*sub), nextPane: hs.NextPane,
		}
		for _, hp := range hs.Panes {
			ps, problem := m.adoptPane(s, hp)
			if problem != "" {
				rep.Problems = append(rep.Problems, problem)
			}
			if ps == nil {
				// The leaf must go, or the layout would claim a pane the table
				// does not have — the second source of truth mux.go exists to
				// prevent.
				if ws, ok := s.set.Find(hp.ID); ok {
					_ = ws.Remove(hp.ID)
				}
				continue
			}
			s.panes[hp.ID] = ps
			if hp.Exited {
				rep.Dead++
			} else {
				rep.Panes++
			}
		}
		if len(s.panes) == 0 {
			// Nothing came back. A session with no panes is not a session, and
			// leaving one would show the user an empty window where their
			// agents used to be.
			continue
		}
		m.mu.Lock()
		m.sessions[s.id] = s
		m.mu.Unlock()
		s.mu.Lock()
		s.applyGeometryLocked()
		s.mu.Unlock()
		rep.Sessions++
		for _, ps := range s.panes {
			if !ps.exited {
				go ps.run(m.opt.ExitDrain)
			}
		}
	}
	return rep, nil
}

// adoptPane rebuilds one pane. It returns a nil state for a pane that could not
// be adopted at all, and a non-empty problem for a pane that came back degraded.
func (m *Mux) adoptPane(s *sess, hp HandoffPane) (*paneState, string) {
	cols, rows := max(1, hp.Cols), max(1, hp.Rows)
	ps := &paneState{
		id: hp.ID, command: append([]string(nil), hp.Command...), dir: hp.Dir,
		scroll: hp.ScrollbackLines, sess: s,
		out:  make(chan []byte, m.opt.OutputBuffer),
		stop: make(chan struct{}), done: make(chan struct{}),
		cols: cols, rows: rows,
	}
	ps.backend = m.opt.NewBackend(cols, rows, hp.ScrollbackLines)

	var problem string
	if len(hp.Snapshot) > 0 {
		snap, err := pane.DecodeSnapshot(hp.Snapshot)
		if err == nil {
			err = ps.backend.Restore(snap)
		}
		if err != nil {
			// ADR-001's rule: an unreadable snapshot means a clean repaint, not
			// a refused pane. The agent is alive and will redraw.
			problem = fmt.Sprintf("pane %s: grid not restored, it will repaint blank until the program redraws: %v", hp.ID, err)
		}
	}

	if hp.Exited {
		// A dead pane keeps its grid and its exit status and runs nothing. Its
		// done channel is closed up front because nothing will start the
		// publisher that would otherwise close it, and ClosePane waits on it.
		close(ps.done)
		ps.exited = true
		ps.final = hp.Snapshot
		ps.exitErr = hp.ExitErr
		ps.exitCode = hp.ExitCode
		ps.runner = newDeadRunner(ps.backend, hp.PID, hp.ExitCode, hp.ExitErr)
		return ps, problem
	}
	if hp.MasterFD <= 0 {
		return nil, fmt.Sprintf("pane %s: live but carried no pty descriptor; it cannot be adopted", hp.ID)
	}

	// The tee, not the emulator: a pane's output has to reach the Mux's
	// subscribers as well as its grid, exactly as NewPane wires it.
	r, err := adoptPTYRunner(&outputTee{PaneBackend: ps.backend, ps: ps}, hp.MasterFD, hp.SlaveFD, hp.PID)
	if err != nil {
		_ = ps.backend.Close()
		return nil, fmt.Sprintf("pane %s (pid %d): %v", hp.ID, hp.PID, err)
	}
	ps.runner = r
	return ps, problem
}

// deadRunner stands in for a pane whose program was already gone when the
// handoff was prepared. It owns no process and no descriptor; it exists so that
// the rest of the Mux — which asks every pane for a pid and an exit status — does
// not need a nil check on a path that is otherwise identical.
type deadRunner struct {
	backend pane.PaneBackend
	pid     int
	code    int
	err     string
	done    chan struct{}
}

// newDeadRunner closes the exit channel at construction.
//
// Building it on the first ask instead would make [deadRunner.Exited] a write
// as well as a read, and Exited is part of a [Runner] interface whose other
// implementation is safe to ask from any goroutine. Nothing calls it on a dead
// pane today — a pane adopted as already-exited never starts the publisher that
// would — so this is about not leaving a trap for the first caller that does.
func newDeadRunner(backend pane.PaneBackend, pid, code int, err string) *deadRunner {
	d := &deadRunner{backend: backend, pid: pid, code: code, err: err, done: make(chan struct{})}
	close(d.done)
	return d
}

var _ Runner = (*deadRunner)(nil)

func (d *deadRunner) Backend() pane.PaneBackend { return d.backend }
func (d *deadRunner) Pid() int                  { return d.pid }
func (d *deadRunner) ExitCode() int             { return d.code }
func (d *deadRunner) ExitErr() error {
	if d.err == "" {
		return nil
	}
	return errors.New(d.err)
}

// Exited is closed from the start: this pane's program exited before the
// handoff was written. See [newDeadRunner].
func (d *deadRunner) Exited() <-chan struct{} { return d.done }

func (d *deadRunner) Resize(int, int) error { return ErrPaneExited }
func (d *deadRunner) Write([]byte) (int, error) {
	return 0, ErrPaneExited
}

// Close releases the grid. The process is long gone, so there is nothing to
// signal and nothing to wait for.
func (d *deadRunner) Close() error { return d.backend.Close() }
