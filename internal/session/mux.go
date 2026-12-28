package session

// mux.go is the concrete [Manager]: the thing that owns panes and arranges them
// with internal/layout. The interface and its doc comments in session.go are
// the contract; everything here is an implementation note on top of them.
//
// # Why there is no pane-to-leaf map
//
// A PaneID IS a layout.ID, so the only table is panes[PaneID]*paneState, and the
// tree is asked which ids exist and where they are. Removing a leaf therefore
// cannot leave a pane behind, because there is no second place to forget it.
//
// # One geometry code path
//
// Every mutation that can change a rectangle — Create, NewPane, ClosePane, Zoom,
// Resize, Focus — ends in sess.applyGeometry, which asks layout.Tree.Geometry for
// the rectangles and resizes each pane's PTY to the rectangle it was given,
// through *pane.Pane.Resize (never backend.Resize: only the Pane resizes a PTY,
// emulator first). Nothing else calls Resize, so a pane whose PTY disagrees with
// its on-screen rectangle is not a bug that can be introduced one caller at a
// time.
//
// # Locks
//
// Mux.mu guards the session table only. Each session has its own mu guarding its
// layout set, pane table, client sizes and subscriber set. The order is Mux.mu
// then sess.mu, never the reverse, and no pane goroutine ever takes Mux.mu.
// Blocking work (pane.Start, Pane.Close, which can take seconds) happens outside
// both.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
)

// Errors reported by [Mux].
var (
	// ErrNoSession means no session has that id (or it has been killed).
	ErrNoSession = errors.New("session: no such session")
	// ErrNoPane means the session has no pane with that id.
	ErrNoPane = errors.New("session: no such pane")
	// ErrClosed means the Manager has been closed.
	ErrClosed = errors.New("session: manager closed")
	// ErrPaneExited means the pane's program has exited: its grid is still
	// readable through Snapshot, but it accepts no more input.
	ErrPaneExited = errors.New("session: pane has exited")
	// ErrBracketedPaste means a Write payload contained a bracketed-paste
	// marker. See [Manager.Write]: Write goes straight to the PTY, so a
	// pre-wrapped payload would bypass the sanitiser in internal/pane and
	// re-open the prompt injection the Phase 2 gate tests exist to prevent.
	// Paste belongs on the backend's Paste method.
	ErrBracketedPaste = errors.New("session: write payload contains a bracketed-paste marker; use the backend's Paste")
)

// Defaults.
const (
	// DefaultCols and DefaultRows are the viewport a session gets when
	// CreateSpec leaves it zero. A zero-sized session is a layout bug upstream
	// and 80x24 is a better answer than refusing to start the agent.
	DefaultCols = 80
	DefaultRows = 24

	// DefaultSubscriberBuffer is how many events a subscriber may fall behind
	// before its events are dropped and it is told to repaint. It is deep
	// enough that an ordinary client with a stalled frame does not lose output,
	// and shallow enough that a dead client costs a bounded amount of memory.
	DefaultSubscriberBuffer = 512

	// DefaultOutputBuffer is how many output chunks may queue between a pane's
	// PTY pump and its publisher goroutine.
	DefaultOutputBuffer = 256

	// DefaultExitDrain is how long a pane's publisher keeps draining output
	// after the child was reaped, so the last frame of a crash is published
	// before EventPaneExit.
	DefaultExitDrain = 150 * time.Millisecond
)

// Runner is the part of *pane.Pane that a Mux uses. It exists so tests can run
// the manager against a pane that owns no PTY and no process (see
// [Options].Start); production always uses *pane.Pane.
type Runner interface {
	Backend() pane.PaneBackend
	Resize(cols, rows int) error
	Write(b []byte) (int, error)
	Close() error
	Exited() <-chan struct{}
	ExitErr() error
	// ExitCode is the child's status once Exited is closed, or -1 when it is
	// unknown or the child was signalled.
	ExitCode() int
	Pid() int
}

var _ Runner = (*pane.Pane)(nil)

// Options configures a [Mux]. The zero value is valid and used by [New].
type Options struct {
	// Start starts a pane. Defaults to pane.Start. A Mux always passes a
	// Backend in the Config (its output tee), so a Start that honours
	// Config.Backend keeps the fan-out working.
	Start func(pane.Config) (Runner, error)
	// NewBackend builds the emulator a pane renders into. Defaults to
	// pane.NewVT. A test that does not need an emulator returns pane.NewFake.
	NewBackend func(cols, rows, scrollbackLines int) pane.PaneBackend
	// Constraints are the layout sizing rules used when CreateSpec leaves them
	// zero. Defaults to layout.DefaultConstraints.
	Constraints layout.Constraints
	// SubscriberBuffer, OutputBuffer and ExitDrain default to the Default*
	// constants above.
	SubscriberBuffer int
	OutputBuffer     int
	ExitDrain        time.Duration
}

// Mux is the concrete [Manager]. Safe for concurrent use.
type Mux struct {
	opt Options

	mu       sync.Mutex
	closed   bool
	sessions map[ID]*sess
	nextSess uint64
	// handoff is set while a daemon handoff is prepared and unresolved. It
	// gates every verb that would START a process, because a pane created
	// after the handoff was written is a pane the new image has never heard of
	// and whose PTY the exec would hand to nobody. See handoff_mux.go.
	handoff bool
}

var _ Manager = (*Mux)(nil)

// New returns a Mux with default options.
func New() *Mux { return NewWithOptions(Options{}) }

// NewWithOptions returns a Mux, filling unset options with their defaults.
func NewWithOptions(o Options) *Mux {
	if o.Start == nil {
		o.Start = func(cfg pane.Config) (Runner, error) { return pane.Start(cfg) }
	}
	if o.NewBackend == nil {
		o.NewBackend = func(cols, rows, scrollback int) pane.PaneBackend {
			return pane.NewVT(cols, rows, scrollback)
		}
	}
	if o.Constraints == (layout.Constraints{}) {
		o.Constraints = layout.DefaultConstraints
	}
	if o.SubscriberBuffer <= 0 {
		o.SubscriberBuffer = DefaultSubscriberBuffer
	}
	if o.OutputBuffer <= 0 {
		o.OutputBuffer = DefaultOutputBuffer
	}
	if o.ExitDrain <= 0 {
		o.ExitDrain = DefaultExitDrain
	}
	return &Mux{opt: o, sessions: make(map[ID]*sess)}
}

// sess is one session: a layout set, the panes in it, the clients attached to it
// and the subscribers watching it.
type sess struct {
	mux     *Mux
	id      ID
	name    string
	created time.Time
	origin  string // CreateSpec.Origin; fixed for the session's life

	mu      sync.Mutex
	set     *layout.Set
	panes   map[PaneID]*paneState
	clients map[string]viewport
	// baseCols/baseRows is the viewport used when no client is attached, so a
	// session that everyone detaches from keeps a sane size rather than zero.
	baseCols, baseRows int
	subs               map[uint64]*sub
	nextSub            uint64
	nextPane           uint64
	killed             bool
}

type viewport struct{ cols, rows int }

// paneState is one pane: its runner, the emulator it renders into, the size its
// PTY is actually at, and the publisher goroutine draining its output.
type paneState struct {
	id      PaneID
	command []string
	// dir and scroll are the spec a pane was started with, kept so a handoff
	// can describe it. Nothing else reads them: the running child already has
	// its working directory and its emulator already has its ring.
	dir     string
	scroll  int
	runner  Runner
	backend pane.PaneBackend // the inner emulator, NOT the tee
	sess    *sess

	out     chan []byte
	dropped atomic.Bool
	// gapAfter is how many more queued chunks must be published before the
	// pending drop's marker is due. See [paneState.announceGapLocked].
	gapAfter atomic.Int64
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}

	// guarded by sess.mu
	cols, rows int
	rect       pane.Region
	exited     bool
	exitErr    string
	exitCode   int
	exitedAt   time.Time
	final      []byte // encoded snapshot captured at exit
	gone       bool   // closed by ClosePane/Kill
}

// Create implements [Manager].
func (m *Mux) Create(ctx context.Context, spec CreateSpec) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	cons := spec.Constraints
	if cons == (layout.Constraints{}) {
		cons = m.opt.Constraints
	}
	cols, rows := spec.Cols, spec.Rows
	if cols < 1 {
		cols = DefaultCols
	}
	if rows < 1 {
		rows = DefaultRows
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Info{}, ErrClosed
	}
	if m.handoff {
		m.mu.Unlock()
		return Info{}, ErrHandoffInProgress
	}
	m.nextSess++
	id := ID(fmt.Sprintf("s%d", m.nextSess))
	name := spec.Name
	if name == "" {
		name = string(id)
	}
	s := &sess{
		mux:      m,
		id:       id,
		name:     name,
		created:  time.Now(),
		origin:   spec.Origin,
		set:      layout.NewSet("main", cons),
		panes:    make(map[PaneID]*paneState),
		clients:  make(map[string]viewport),
		baseCols: cols,
		baseRows: rows,
		subs:     make(map[uint64]*sub),
	}
	m.sessions[id] = s
	m.mu.Unlock()

	if spec.First != nil {
		if _, err := m.NewPane(ctx, id, *spec.First); err != nil {
			// A session whose first pane could not start is not a session.
			_ = m.Kill(context.WithoutCancel(ctx), id)
			return Info{}, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked(), nil
}

// List implements [Manager].
func (m *Mux) List(ctx context.Context) ([]Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	all := make([]*sess, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()

	out := make([]Info, 0, len(all))
	for _, s := range all {
		s.mu.Lock()
		out = append(out, s.infoLocked())
		s.mu.Unlock()
	}
	// Stable order: creation order, and ID when two sessions share a creation
	// time. The tie-break is not theoretical — Windows' wall clock is coarse
	// enough that two sessions created in the same millisecond carry the SAME
	// timestamp, and without it `hv ls` reorders itself between calls. A list
	// that reorders under the hand is the same defect internal/rank exists
	// to avoid: you cannot select from it.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Get implements [Manager].
func (m *Mux) Get(ctx context.Context, id ID) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	s, err := m.session(id)
	if err != nil {
		return Info{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked(), nil
}

// Kill implements [Manager]: it ends a session AND the panes in it.
func (m *Mux) Kill(ctx context.Context, id ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	s, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	delete(m.sessions, id)
	m.mu.Unlock()

	s.mu.Lock()
	if s.killed {
		s.mu.Unlock()
		return nil
	}
	s.killed = true
	victims := make([]*paneState, 0, len(s.panes))
	for pid, ps := range s.panes {
		ps.gone = true
		victims = append(victims, ps)
		delete(s.panes, pid)
	}
	s.publishLocked(Event{Kind: EventSessionClosed, Session: s.id})
	for key, sb := range s.subs {
		sb.close()
		delete(s.subs, key)
	}
	s.mu.Unlock()

	var firstErr error
	for _, ps := range victims {
		if err := ps.shutdown(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Close implements [Manager]. Per the package contract it does NOT kill panes:
// a pane outlives its clients, and the Manager is a client of last resort. It
// closes every subscription (so clients see their stream end), forgets attached
// clients, and refuses further work.
//
// What that leaves is worth stating exactly, because it is a way to orphan
// child processes: the panes keep running, and after Close the only two calls
// that still reach them are [Mux.Backend] and [Mux.Kill]. Everything else
// answers ErrClosed. So the daemon's shutdown verb should List+Kill every
// session it means to end BEFORE calling Close — and if it did not, Kill by id
// still works afterwards, which is the only reason a Close-first shutdown is
// recoverable rather than a permanent process leak.
func (m *Mux) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	all := make([]*sess, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()

	for _, s := range all {
		s.mu.Lock()
		for key, sb := range s.subs {
			sb.close()
			delete(s.subs, key)
		}
		s.clients = make(map[string]viewport)
		s.mu.Unlock()
	}
	return nil
}

// NewPane implements [Manager].
func (m *Mux) NewPane(ctx context.Context, id ID, spec PaneSpec) (PaneInfo, error) {
	if err := ctx.Err(); err != nil {
		return PaneInfo{}, err
	}
	if len(spec.Command) == 0 {
		return PaneInfo{}, errors.New("session: new pane: no command")
	}
	s, err := m.session(id)
	if err != nil {
		return PaneInfo{}, err
	}
	if m.HandoffPending() {
		return PaneInfo{}, ErrHandoffInProgress
	}

	orient := spec.Split
	if !orient.Valid() {
		orient = layout.Columns
	}

	// Reserve the id and work out the target leaf under the lock, then do the
	// blocking start outside it.
	s.mu.Lock()
	if s.killed {
		s.mu.Unlock()
		return PaneInfo{}, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	ws := s.set.Active()
	target := spec.Target
	if target == "" {
		target = ws.Tree.Focus()
	} else {
		// A restart can split an exited pane in a hidden workspace.
		owner, ok := s.set.Find(target)
		if !ok || !owner.Tree.IsLeaf(target) {
			s.mu.Unlock()
			return PaneInfo{}, fmt.Errorf("%w: %s", ErrNoPane, target)
		}
		ws = owner
	}
	var pid PaneID
	for {
		s.nextPane++
		pid = PaneID(fmt.Sprintf("%s.p%d", s.id, s.nextPane))
		if _, used := s.set.Find(pid); !used {
			break
		}
	}
	cols, rows := s.effectiveLocked()
	s.mu.Unlock()

	// A new pane starts at the size it will have once the split is applied,
	// not at the whole viewport: starting an agent at the wrong size makes it
	// paint once at that size and only repaint on the SIGWINCH that follows.
	startCols, startRows := cols, rows
	if target != "" {
		if orient == layout.Columns {
			startCols = max(1, cols/2)
		} else {
			startRows = max(1, rows/2)
		}
	}

	ps := &paneState{
		id:      pid,
		command: append([]string(nil), spec.Command...),
		dir:     spec.Dir,
		scroll:  spec.ScrollbackLines,
		sess:    s,
		out:     make(chan []byte, m.opt.OutputBuffer),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		cols:    startCols,
		rows:    startRows,
	}
	ps.backend = m.opt.NewBackend(startCols, startRows, spec.ScrollbackLines)
	cfg := pane.Config{
		Cols:            startCols,
		Rows:            startRows,
		Command:         spec.Command[0],
		Args:            spec.Command[1:],
		Dir:             spec.Dir,
		Env:             spec.Env,
		ScrollbackLines: spec.ScrollbackLines,
		Backend:         &outputTee{PaneBackend: ps.backend, ps: ps},
	}
	r, err := m.opt.Start(cfg)
	if err != nil {
		_ = ps.backend.Close()
		return PaneInfo{}, fmt.Errorf("session: new pane: %w", err)
	}
	ps.runner = r

	s.mu.Lock()
	if s.killed {
		s.mu.Unlock()
		_ = r.Close()
		return PaneInfo{}, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	// Start ran without the lock. A rename preserves ws, but even a
	// replacement with the same name is a different destination.
	if current, err := s.set.Workspace(ws.Name); err != nil || current != ws {
		s.mu.Unlock()
		_ = r.Close()
		return PaneInfo{}, fmt.Errorf("session: new pane: %w", ErrNoWorkspace)
	}
	if target == "" {
		err = ws.Tree.Add(pid, orient)
	} else {
		err = ws.Tree.Split(target, orient, pid)
	}
	if err != nil {
		s.mu.Unlock()
		_ = r.Close()
		return PaneInfo{}, fmt.Errorf("session: new pane: %w", err)
	}
	s.panes[pid] = ps
	_ = ws.Tree.SetFocus(pid)
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id, Pane: pid})
	info := s.paneInfoLocked(ps)
	s.mu.Unlock()

	go ps.run(m.opt.ExitDrain)
	return info, nil
}

// ClosePane implements [Manager]: it removes the leaf so its sibling reclaims
// the space, and ends the program in it.
func (m *Mux) ClosePane(ctx context.Context, id ID, p PaneID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	ps, ok := s.panes[p]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNoPane, p)
	}
	ws, ok := s.set.Find(p)
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNoPane, p)
	}
	if err := ws.Remove(p); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("session: close pane: %w", err)
	}
	delete(s.panes, p)
	ps.gone = true
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id, Pane: p})
	s.mu.Unlock()

	return ps.shutdown()
}

// Write implements [Manager].
func (m *Mux) Write(ctx context.Context, id ID, p PaneID, b []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if containsPasteMarker(b) {
		return ErrBracketedPaste
	}
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	ps, ok := s.panes[p]
	exited := ok && ps.exited
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoPane, p)
	}
	if exited {
		return fmt.Errorf("%w: %s", ErrPaneExited, p)
	}
	if _, err := ps.runner.Write(b); err != nil {
		return fmt.Errorf("session: write pane %s: %w", p, err)
	}
	return nil
}

// containsPasteMarker reports whether b holds a bracketed-paste start or end
// marker. See [ErrBracketedPaste].
func containsPasteMarker(b []byte) bool {
	return bytes.Contains(b, []byte("\x1b[200~")) || bytes.Contains(b, []byte("\x1b[201~"))
}

// Resize implements [Manager]: it records ONE client's viewport and lays the
// session out at the smallest attached viewport. Passing a non-positive size
// forgets the client, which is what [Mux.Detach] does by name.
func (m *Mux) Resize(ctx context.Context, id ID, client string, cols, rows int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The rectangles BEFORE the client set changes: rectsLocked derives them
	// from the effective viewport, so reading it after the change would compare
	// the new layout with itself and never report a change.
	before := s.rectsLocked()
	if cols < 1 || rows < 1 {
		delete(s.clients, client)
	} else {
		s.clients[client] = viewport{cols, rows}
	}
	s.applyGeometryLocked()
	if !sameRects(before, s.rectsLocked()) {
		s.publishLocked(Event{Kind: EventLayout, Session: s.id})
	}
	return nil
}

// Detach forgets a client's viewport, so the session grows back to the smallest
// REMAINING client (or to its base size when the last one leaves). It does not
// touch the panes: a pane outlives its clients.
//
// It is not on [Manager] because the interface was frozen before this lane; the
// daemon calls it on the concrete type when a connection drops. Resize with a
// non-positive size is the equivalent for a caller that only has the interface.
func (m *Mux) Detach(ctx context.Context, id ID, client string) error {
	return m.Resize(ctx, id, client, 0, 0)
}

// Focus implements [Manager].
func (m *Mux) Focus(ctx context.Context, id ID, p PaneID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.set.Find(p)
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoPane, p)
	}
	if err := ws.SetFocus(p); err != nil {
		return fmt.Errorf("session: focus: %w", err)
	}
	if ws != s.set.Active() {
		if err := s.set.Activate(ws.Name); err != nil {
			return fmt.Errorf("session: focus: %w", err)
		}
		s.applyGeometryLocked()
	}
	s.publishLocked(Event{Kind: EventLayout, Session: s.id, Pane: p})
	return nil
}

// Zoom implements [Manager].
func (m *Mux) Zoom(ctx context.Context, id ID, p PaneID, zoom bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ws := s.set.Active()
	if zoom {
		if _, ok := s.panes[p]; !ok {
			return fmt.Errorf("%w: %s", ErrNoPane, p)
		}
		if err := ws.Tree.Zoom(p); err != nil {
			return fmt.Errorf("session: zoom: %w", err)
		}
	} else {
		ws.Tree.Unzoom()
	}
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id, Pane: p})
	return nil
}

// RatioSetter is the optional ability to move a divider: set a split's share of
// its container in the session's active workspace. It is not on [Manager],
// whose method set is frozen, so a caller type-asserts it, as the daemon and
// the pane view do. Both the Mux and the daemon client implement it.
type RatioSetter interface {
	SetRatio(ctx context.Context, id ID, split layout.ID, ratio float64) error
}

var _ RatioSetter = (*Mux)(nil)

// SetRatio implements [RatioSetter]. ratio is the first child's share and must
// lie strictly between 0 and 1; minimum pane sizes are enforced when the tree
// is tiled, so a ratio a small container cannot honour is kept, not refused.
// Every pane is resized to its new rectangle before this returns, and
// subscribers get one EventLayout.
func (m *Mux) SetRatio(ctx context.Context, id ID, split layout.ID, ratio float64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !(ratio > 0 && ratio < 1) { // also refuses NaN
		return fmt.Errorf("session: ratio %v is not between 0 and 1", ratio)
	}
	s, err := m.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.set.Active().Tree.SetRatio(split, ratio); err != nil {
		return fmt.Errorf("session: ratio: %w", err)
	}
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id})
	return nil
}

// Snapshot implements [Manager]. A pane that has exited answers with the
// snapshot taken when it died, so a client can still see why.
func (m *Mux) Snapshot(ctx context.Context, id ID, p PaneID, scrollbackLines int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := m.session(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	ps, ok := s.panes[p]
	var final []byte
	if ok && ps.exited {
		final = ps.final
	}
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoPane, p)
	}
	if final != nil {
		return final, nil
	}
	return encodeSnapshot(ps.backend, scrollbackLines)
}

// encodeSnapshot takes a snapshot of one backend, honouring a scrollback window
// when the backend supports one (x/vt does; pane.Fake does not).
func encodeSnapshot(b pane.PaneBackend, scrollbackLines int) ([]byte, error) {
	var (
		snap *pane.Snapshot
		err  error
	)
	if w, ok := b.(interface {
		SnapshotWindow(int) (*pane.Snapshot, error)
	}); ok && scrollbackLines > 0 {
		snap, err = w.SnapshotWindow(scrollbackLines)
	} else {
		snap, err = b.Snapshot()
	}
	if err != nil {
		return nil, fmt.Errorf("session: snapshot: %w", err)
	}
	out, err := pane.EncodeSnapshot(snap)
	if err != nil {
		return nil, fmt.Errorf("session: snapshot: %w", err)
	}
	return out, nil
}

// Backend implements [Manager]. It returns the emulator itself, not the Mux's
// output tee, so an in-process renderer's guarded type assertions for the x/vt
// extras (Title, Modes, SnapshotWindow) still find them.
func (m *Mux) Backend(id ID, p PaneID) (pane.PaneBackend, bool) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, ok := s.panes[p]
	if !ok {
		return nil, false
	}
	return ps.backend, true
}

// Rects returns the current rectangle of every visible pane.
//
// It is not on [Manager] because session.PaneInfo.Geometry is a layout.Info —
// a node view with no rectangle in it — and the interface was frozen before
// this lane. A renderer needs the rectangles, and recomputing them from the
// tree in the UI would be the second source of truth this package exists to
// prevent, so the concrete type answers them. PaneInfo.Cols/Rows still carry
// each pane's size, which is the rectangle's size by construction.
func (m *Mux) Rects(id ID) (map[PaneID]pane.Region, error) {
	s, err := m.session(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rectsLocked(), nil
}

// Viewport returns the session's effective viewport: the smallest attached
// client, or its base size when nothing is attached.
func (m *Mux) Viewport(id ID) (cols, rows int, err error) {
	s, e := m.session(id)
	if e != nil {
		return 0, 0, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cols, rows = s.effectiveLocked()
	return cols, rows, nil
}

func (m *Mux) session(id ID) (*sess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	s, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	return s, nil
}

// effectiveLocked is the session's viewport: the SMALLEST attached client, per
// the Manager.Resize contract — anything larger draws off the edge of the
// smaller client. With no client attached the base size stands, and the smallest
// client detaching grows the session back because the minimum is recomputed
// from scratch every time rather than remembered.
func (s *sess) effectiveLocked() (int, int) {
	cols, rows := 0, 0
	for _, v := range s.clients {
		if cols == 0 || v.cols < cols {
			cols = v.cols
		}
		if rows == 0 || v.rows < rows {
			rows = v.rows
		}
	}
	if cols < 1 {
		cols = s.baseCols
	}
	if rows < 1 {
		rows = s.baseRows
	}
	return max(1, cols), max(1, rows)
}

// applyGeometryLocked is THE place a PTY is resized. It asks layout for the
// rectangles and makes every pane's PTY match the rectangle it was given.
func (s *sess) applyGeometryLocked() {
	cols, rows := s.effectiveLocked()
	ws := s.set.Active()
	rects := ws.Tree.Geometry(pane.Region{Width: cols, Height: rows})
	for id, ps := range s.panes {
		r, visible := rects[id]
		if !visible {
			// Hidden by zoom: it has no rectangle, so it keeps the size it had.
			// Unzooming restores its rectangle and resizes it back.
			ps.rect = pane.Region{}
			continue
		}
		ps.rect = r
		// A degenerate container can hand out a zero-width leaf; a PTY cannot
		// be zero-sized, so it is clamped to one cell. The pane is unusable
		// either way and layout.Tree.Fits is how a UI refuses to render.
		w, h := max(1, r.Width), max(1, r.Height)
		if ps.exited || ps.gone {
			// There is no PTY left to resize, so do not record a new size
			// either: Cols/Rows is what a remote client lays the pane's
			// Snapshot out with, and that grid is frozen at the size it died
			// at. The rectangle above is still updated, because the dead pane
			// does still occupy one.
			continue
		}
		if ps.cols == w && ps.rows == h {
			continue
		}
		// Through *pane.Pane, never backend.Resize: only the Pane resizes a
		// PTY, and it does the emulator first.
		if err := ps.runner.Resize(w, h); err != nil {
			// Leave the bookkeeping at the size the PTY is still at rather
			// than reporting the size that was asked for: a swallowed failure
			// that also updates Cols/Rows is exactly how a pane comes to claim
			// a geometry it does not have. The next mutation retries.
			continue
		}
		ps.cols, ps.rows = w, h
	}
}

func (s *sess) rectsLocked() map[PaneID]pane.Region {
	cols, rows := s.effectiveLocked()
	ws := s.set.Active()
	all := ws.Tree.Geometry(pane.Region{Width: cols, Height: rows})
	out := make(map[PaneID]pane.Region, len(all))
	for id, r := range all {
		if _, ok := s.panes[id]; ok {
			out[id] = r
		}
	}
	return out
}

func sameRects(a, b map[PaneID]pane.Region) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func (s *sess) infoLocked() Info {
	ws := s.set.Active()
	leaves := s.set.Panes()
	panes := make([]PaneInfo, 0, len(leaves))
	for _, id := range leaves {
		ps, ok := s.panes[id]
		if !ok {
			continue
		}
		panes = append(panes, s.paneInfoLocked(ps))
	}
	zoomed, _ := ws.Tree.Zoomed()
	// An encode error leaves Layout nil, which a renderer reads as "not
	// known" and tiles provisionally: a worse picture, never a wrong one.
	tree, _ := ws.Tree.EncodeTree()
	return Info{
		ID:         s.id,
		Name:       s.name,
		Workspace:  ws.Name,
		Workspaces: s.workspacesLocked(),
		Panes:      panes,
		Focused:    ws.Focus(),
		Zoomed:     zoomed,
		Attached:   len(s.clients),
		Created:    s.created,
		Origin:     s.origin,
		Layout:     tree,
	}
}

func (s *sess) paneInfoLocked(ps *paneState) PaneInfo {
	info := PaneInfo{
		ID:       ps.id,
		Cols:     ps.cols,
		Rows:     ps.rows,
		Pid:      ps.runner.Pid(),
		Exited:   ps.exited,
		ExitErr:  ps.exitErr,
		ExitCode: ps.exitCodeOrUnknown(),
		ExitedAt: ps.exitedAt,
		Command:  append([]string(nil), ps.command...),
		Dir:      ps.dir,
	}
	if ws, ok := s.set.Find(ps.id); ok {
		info.Workspace = ws.Name
		if ni, err := ws.Tree.Info(ps.id); err == nil {
			info.Geometry = ni
		}
	}
	// The x/vt extras are optional on PaneBackend, so the assertion is guarded.
	if t, ok := ps.backend.(interface{ Title() string }); ok {
		info.Title = t.Title()
	}
	return info
}

// outputTee is the fan-out's tap. It sits between the pane's PTY pump and the
// emulator so that session can publish output WITHOUT a second reader on the
// PTY (two readers on a PTY split escape sequences between them, which is a
// corrupt-render bug that only shows up under load).
//
// It must never block: PaneBackend.Write is documented as "MUST NOT block on
// anything but its own lock", and blocking here stalls the PTY reader and the
// agent stops rendering. Publishing is therefore a non-blocking send with a
// drop, which is the same rule one level down from the subscriber fan-out.
type outputTee struct {
	pane.PaneBackend
	ps *paneState
}

func (t *outputTee) Write(p []byte) (int, error) {
	// Feed the emulator FIRST, so a subscriber that reacts to the event by
	// fetching a Snapshot cannot see a grid that is missing those bytes.
	n, err := t.PaneBackend.Write(p)
	if n > 0 {
		t.ps.offer(p[:n])
	}
	return n, err
}

// offer queues a copy of one output chunk for publication.
//
// The copy is not optional: p is *pane.Pane's io.Copy buffer, which is reused on
// the very next read, and the publish is asynchronous. Nothing here is pooled,
// so no subscriber can observe a mutated buffer — Event.Data is documented as
// valid only until the receiver returns, and this implementation is strictly
// safer than that promise.
func (ps *paneState) offer(p []byte) {
	b := make([]byte, len(p))
	copy(b, p)
	select {
	case ps.out <- b:
	default:
		// The publisher is behind. Dropping here is the same bargain as
		// dropping to a wedged subscriber: the PTY never waits.
		//
		// The queue is full at this instant, so the chunks the marker must
		// follow are the ones in it: at most cap(out). Recording that bound
		// before the flag is what keeps announceGapLocked from waiting for a
		// quiet moment that a flood never provides.
		if !ps.dropped.Load() {
			ps.gapAfter.Store(int64(cap(ps.out)))
		}
		ps.dropped.Store(true)
	}
}

// run is the ONE goroutine per pane that drains output and publishes it, and
// which also publishes the pane's exit. It returns on stop (ClosePane/Kill) or
// after the child has exited and its last output has been flushed, so there is
// no goroutine left per pane and none left per session.
func (ps *paneState) run(exitDrain time.Duration) {
	defer close(ps.done)
	for {
		select {
		case <-ps.stop:
			return
		case b := <-ps.out:
			ps.publish(b)
		case <-ps.runner.Exited():
			ps.drainAfterExit(exitDrain)
			ps.finish()
			return
		}
	}
}

// drainAfterExit keeps publishing for a moment after the child was reaped: the
// PTY pump may still be flushing the program's last frame, and that frame is
// usually the error message explaining the exit.
func (ps *paneState) drainAfterExit(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-ps.stop:
			return
		case b := <-ps.out:
			ps.publish(b)
		case <-t.C:
			return
		}
	}
}

func (ps *paneState) publish(b []byte) {
	s := ps.sess
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publishLocked(Event{Kind: EventPaneOutput, Session: s.id, Pane: ps.id, Data: b})
	ps.announceGapLocked()
}

// announceGapLocked emits the resync marker for output that offer dropped, once
// the backlog that PRECEDED the drop has been published.
//
// The ordering is the whole content of this function. A drop recorded by offer
// happened when ps.out was FULL, so it is strictly after everything still
// queued there. Announcing it early tells a client to repaint from a Snapshot
// that already contains the backlog, and the backlog then arrives as output and
// is rendered a second time — visible corruption, which is worse than the gap
// it was meant to paper over. So the marker waits until the queue has drained
// to the point the drop happened.
//
// [sub.send]'s own overflow marker is the mirror image and is correctly emitted
// BEFORE the next event, because the events it lost are all behind it.
func (ps *paneState) announceGapLocked() {
	if !ps.dropped.Load() {
		return
	}
	// Due when the backlog has drained, and in any case after cap(out) more
	// chunks: under continuous output the queue may never be observed empty,
	// and a repaint hint that waits for quiet is a repaint hint a flooded
	// client never gets. Late by at most the queue depth, never starved.
	if len(ps.out) != 0 && ps.gapAfter.Add(-1) > 0 {
		return
	}
	if ps.dropped.Swap(false) {
		s := ps.sess
		s.publishLocked(Event{Kind: EventResync, Session: s.id, Pane: ps.id})
	}
}

// finish records the pane's death: the last grid, kept so a client can still
// see why it died, and EventPaneExit. It then closes the runner, because keeping
// the backend open to keep the grid would keep the pane's own goroutines alive
// for the rest of the daemon's life. The grid survives as the snapshot.
func (ps *paneState) finish() {
	exitErr := ps.runner.ExitErr()
	exitCode := ps.runner.ExitCode()
	final, err := encodeSnapshot(ps.backend, 0)
	if err != nil {
		final = nil
	}

	s := ps.sess
	s.mu.Lock()
	ps.exited = true
	ps.exitedAt = time.Now()
	ps.final = final
	ps.exitCode = exitCode
	if exitErr != nil {
		ps.exitErr = exitErr.Error()
	}
	// Last chance to announce a gap: no further output will arrive to drain the
	// queue, so a drop recorded during the final flood would otherwise never be
	// signalled and a client would keep a grid missing the bytes it lost.
	if ps.dropped.Swap(false) {
		s.publishLocked(Event{Kind: EventResync, Session: s.id, Pane: ps.id})
	}
	ev := Event{Kind: EventPaneExit, Session: s.id, Pane: ps.id, ExitErr: ps.exitErr, ExitCode: ps.exitCode}
	s.publishLocked(ev)
	s.mu.Unlock()

	_ = ps.runner.Close()
}

// shutdown stops the publisher and ends the program. It is called with no lock
// held, because *pane.Pane.Close waits on the child.
func (ps *paneState) shutdown() error {
	ps.stopOnce.Do(func() { close(ps.stop) })
	<-ps.done
	err := ps.runner.Close()
	if err != nil {
		return fmt.Errorf("session: close pane %s: %w", ps.id, err)
	}
	return nil
}

// exitCodeOrUnknown reports a pane's exit status, and -1 for a pane that is
// still running.
//
// A live pane must NOT report 0: a client showing "exited 0" over a working
// agent is worse than showing nothing, and that is exactly the bug a zero
// default produces, because the field is only written when the pane dies.
// Caller holds s.mu.
func (ps *paneState) exitCodeOrUnknown() int {
	if !ps.exited {
		return -1
	}
	return ps.exitCode
}
