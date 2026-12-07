package e2e

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/layout"
	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/session"
)

// refManager is a reference [session.Manager]: real panes, real layout, real
// event fan-out, and nothing else.
//
// It is NOT a product and it is not a fake either. It exists so that the
// whole-stack tests in this package are executable before the shipping Manager
// lands, and so that every decision the session.Manager doc comment leaves to
// the implementation has one written-down answer the shipping lane can be held
// to. Those are marked CONTRACT below; there are four of them and they are the
// only places this file is interesting.
type refManager struct {
	mu       sync.Mutex
	sessions map[session.ID]*refSession
	seq      int
	closed   bool

	stop chan struct{}
	wg   sync.WaitGroup
}

type refSession struct {
	id      session.ID
	name    string
	created time.Time

	tree *layout.Tree
	// base is the size the session was created at. It is the fallback when no
	// client is attached.
	//
	// CONTRACT 1: a session with NO attached client keeps a size. A pane whose
	// grid collapsed to 0x0 on the last detach would hand the agent a SIGWINCH
	// to nothing and lose its frame, and the whole promise is that detaching
	// changes nothing about the pane.
	baseCols, baseRows int

	panes   map[session.PaneID]*refPane
	clients map[string][2]int

	subs map[*refSub]struct{}
}

type refPane struct {
	p       *pane.Pane
	command []string
	exited  atomic.Bool
	exitErr atomic.Value // string
}

type refSub struct {
	ch      chan session.Event
	dropped atomic.Uint64
	// pending is set when a send was dropped, so the NEXT successful send is a
	// resync marker: Subscribe's contract is "drop its events and tell it to
	// repaint from Snapshot", and a fan-out that only drops has done half of it.
	// A client that is never told cannot know its grid is a lie.
	pending bool
	once    sync.Once
}

func newRefManager(t *testing.T) session.Manager {
	t.Helper()
	m := &refManager{
		sessions: map[session.ID]*refSession{},
		stop:     make(chan struct{}),
	}
	t.Cleanup(func() {
		// Kill explicitly: Close MUST NOT kill panes (see Close), so a test that
		// leaked a real agent process would otherwise leave it running.
		ids, _ := m.List(context.Background())
		for _, info := range ids {
			_ = m.Kill(context.Background(), info.ID)
		}
		_ = m.Close()
	})
	return m
}

func (m *refManager) nextID(prefix string) string {
	m.seq++
	return fmt.Sprintf("%s%d", prefix, m.seq)
}

var errClosedManager = errors.New("e2e: reference manager is closed")

func (m *refManager) lookup(id session.ID) (*refSession, error) {
	if m.closed {
		return nil, errClosedManager
	}
	s, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("e2e: no session %q", id)
	}
	return s, nil
}

func (m *refManager) Create(ctx context.Context, spec session.CreateSpec) (session.Info, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return session.Info{}, errClosedManager
	}
	cols, rows := spec.Cols, spec.Rows
	if cols < 1 {
		cols = 80
	}
	if rows < 1 {
		rows = 24
	}
	c := spec.Constraints
	if c == (layout.Constraints{}) {
		c = layout.DefaultConstraints
	}
	s := &refSession{
		id:       session.ID(m.nextID("s")),
		name:     spec.Name,
		created:  time.Now(),
		tree:     layout.NewEmpty(c),
		baseCols: cols, baseRows: rows,
		panes:   map[session.PaneID]*refPane{},
		clients: map[string][2]int{},
		subs:    map[*refSub]struct{}{},
	}
	m.sessions[s.id] = s
	id := s.id
	m.mu.Unlock()

	if spec.First != nil {
		if _, err := m.NewPane(ctx, id, *spec.First); err != nil {
			_ = m.Kill(ctx, id)
			return session.Info{}, err
		}
	}
	return m.Get(ctx, id)
}

func (m *refManager) List(context.Context) ([]session.Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]session.Info, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, m.infoLocked(s))
	}
	return out, nil
}

func (m *refManager) Get(_ context.Context, id session.ID) (session.Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.lookup(id)
	if err != nil {
		return session.Info{}, err
	}
	return m.infoLocked(s), nil
}

// effectiveLocked is the session's size: the SMALLEST attached viewport, or the
// session's base size when nothing is attached.
//
// CONTRACT 2: a zero or negative viewport from a client means "unconstrained",
// which is how a detach is expressed — Resize(id, client, 0, 0). session.Manager
// has no RemoveClient, and inventing one would be a protocol change; the
// daemon's detach handler calls Resize with zeroes instead. Zero must NOT be
// taken literally as a 0-column viewport, which would make every detach collapse
// the grid.
func (s *refSession) effectiveLocked() (int, int) {
	cols, rows := 0, 0
	for _, v := range s.clients {
		if v[0] <= 0 || v[1] <= 0 {
			continue
		}
		if cols == 0 || v[0] < cols {
			cols = v[0]
		}
		if rows == 0 || v[1] < rows {
			rows = v[1]
		}
	}
	if cols == 0 || rows == 0 {
		return s.baseCols, s.baseRows
	}
	return cols, rows
}

func (s *refSession) outerLocked() pane.Region {
	c, r := s.effectiveLocked()
	return pane.Region{Width: c, Height: r}
}

func (m *refManager) infoLocked(s *refSession) session.Info {
	outer := s.outerLocked()
	rects := s.tree.Geometry(outer)
	info := session.Info{
		ID:       s.id,
		Name:     s.name,
		Focused:  s.tree.Focus(),
		Attached: len(s.clients),
		Created:  s.created,
	}
	for _, id := range s.tree.Leaves() {
		rp, ok := s.panes[id]
		if !ok {
			continue
		}
		ni, _ := s.tree.Info(id)
		r := rects[id]
		exitErr, _ := rp.exitErr.Load().(string)
		pi := session.PaneInfo{
			ID:       id,
			Geometry: ni,
			Cols:     r.Width,
			Rows:     r.Height,
			Pid:      rp.p.Pid(),
			Exited:   rp.exited.Load(),
			ExitErr:  exitErr,
			Command:  rp.command,
		}
		if tv, ok := rp.p.Backend().(interface{ Title() string }); ok {
			pi.Title = tv.Title()
		}
		info.Panes = append(info.Panes, pi)
	}
	return info
}

func (m *refManager) NewPane(_ context.Context, id session.ID, spec session.PaneSpec) (session.PaneInfo, error) {
	if len(spec.Command) == 0 {
		return session.PaneInfo{}, errors.New("e2e: NewPane: no command")
	}
	m.mu.Lock()
	s, err := m.lookup(id)
	if err != nil {
		m.mu.Unlock()
		return session.PaneInfo{}, err
	}
	pid := session.PaneID(m.nextID("p"))
	orient := spec.Split
	if !orient.Valid() {
		orient = layout.Columns
	}
	switch {
	case s.tree.Empty():
		err = s.tree.Add(pid, orient)
	default:
		target := spec.Target
		if target == "" || !s.tree.Has(target) {
			target = s.tree.Focus()
		}
		err = s.tree.Split(target, orient, pid)
	}
	if err != nil {
		m.mu.Unlock()
		return session.PaneInfo{}, err
	}
	outer := s.outerLocked()
	rect, err := s.tree.Rect(pid, outer)
	if err != nil {
		_ = s.tree.Remove(pid)
		m.mu.Unlock()
		return session.PaneInfo{}, err
	}
	m.mu.Unlock()

	p, err := pane.Start(pane.Config{
		Cols: rect.Width, Rows: rect.Height,
		Command:         spec.Command[0],
		Args:            spec.Command[1:],
		Dir:             spec.Dir,
		Env:             spec.Env,
		ScrollbackLines: spec.ScrollbackLines,
	})
	if err != nil {
		m.mu.Lock()
		_ = s.tree.Remove(pid)
		m.mu.Unlock()
		return session.PaneInfo{}, err
	}
	rp := &refPane{p: p, command: spec.Command}

	m.mu.Lock()
	s.panes[pid] = rp
	_ = s.tree.SetFocus(pid)
	m.mu.Unlock()

	m.watch(s, pid, rp)
	m.applyGeometry(s)
	m.publish(s, session.Event{Kind: session.EventLayout, Session: s.id})

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, pi := range m.infoLocked(s).Panes {
		if pi.ID == pid {
			return pi, nil
		}
	}
	return session.PaneInfo{ID: pid}, nil
}

// watch turns a pane into events.
//
// CONTRACT 3: there is no output callback on *pane.Pane — pump() copies the PTY
// into the backend and tells nobody — so a Manager learns about output by
// draining [pane.PaneBackend.Damage] on a ticker. Damage is a DRAIN, so the
// Manager must be the only caller: anything else that drains it (an in-process
// renderer calling Damage itself) steals the Manager's notifications and the
// pane silently stops producing events. In-process clients therefore paint from
// Backend()'s cells on the Manager's EventPaneOutput, never from their own
// Damage() call.
func (m *refManager) watch(s *refSession, id session.PaneID, rp *refPane) {
	m.wg.Add(2)
	go func() {
		defer m.wg.Done()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-rp.p.Exited():
				// One last sweep so the final frame is not lost between the
				// program's write and its exit.
				if d := rp.p.Backend().Damage(); len(d) > 0 {
					m.publish(s, session.Event{Kind: session.EventPaneOutput, Session: s.id, Pane: id})
				}
				return
			case <-tick.C:
				if d := rp.p.Backend().Damage(); len(d) > 0 {
					m.publish(s, session.Event{Kind: session.EventPaneOutput, Session: s.id, Pane: id})
				}
			}
		}
	}()
	go func() {
		defer m.wg.Done()
		select {
		case <-m.stop:
			return
		case <-rp.p.Exited():
		}
		rp.exited.Store(true)
		msg := ""
		if err := rp.p.ExitErr(); err != nil {
			msg = err.Error()
		}
		rp.exitErr.Store(msg)
		// Give the output watcher a moment to flush the last frame before the
		// exit event tells a client to stop expecting any.
		time.Sleep(30 * time.Millisecond)
		m.publish(s, session.Event{
			Kind: session.EventPaneExit, Session: s.id, Pane: id, ExitErr: msg,
		})
	}()
}

func (m *refManager) ClosePane(_ context.Context, id session.ID, p session.PaneID) error {
	m.mu.Lock()
	s, err := m.lookup(id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	rp, ok := s.panes[p]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("e2e: no pane %q", p)
	}
	delete(s.panes, p)
	_ = s.tree.Remove(p)
	m.mu.Unlock()

	err = rp.p.Close()
	m.applyGeometry(s)
	m.publish(s, session.Event{Kind: session.EventLayout, Session: id})
	return err
}

func (m *refManager) Kill(_ context.Context, id session.ID) error {
	m.mu.Lock()
	s, err := m.lookup(id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	delete(m.sessions, id)
	panes := make([]*refPane, 0, len(s.panes))
	for _, rp := range s.panes {
		panes = append(panes, rp)
	}
	s.panes = map[session.PaneID]*refPane{}
	m.mu.Unlock()

	var errs []error
	for _, rp := range panes {
		if err := rp.p.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	m.publish(s, session.Event{Kind: session.EventSessionClosed, Session: id})
	return errors.Join(errs...)
}

func (m *refManager) paneOf(id session.ID, p session.PaneID) (*refPane, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.lookup(id)
	if err != nil {
		return nil, err
	}
	rp, ok := s.panes[p]
	if !ok {
		return nil, fmt.Errorf("e2e: no pane %q in session %q", p, id)
	}
	return rp, nil
}

func (m *refManager) Write(_ context.Context, id session.ID, p session.PaneID, b []byte) error {
	rp, err := m.paneOf(id, p)
	if err != nil {
		return err
	}
	n, err := rp.p.Write(b)
	if err != nil {
		return err
	}
	if n != len(b) {
		return fmt.Errorf("e2e: short write to pane %q: %d of %d", p, n, len(b))
	}
	return nil
}

func (m *refManager) Resize(_ context.Context, id session.ID, client string, cols, rows int) error {
	m.mu.Lock()
	s, err := m.lookup(id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if cols <= 0 || rows <= 0 {
		delete(s.clients, client)
	} else {
		s.clients[client] = [2]int{cols, rows}
	}
	m.mu.Unlock()

	m.applyGeometry(s)
	m.publish(s, session.Event{Kind: session.EventLayout, Session: id})
	return nil
}

// applyGeometry pushes the layout's geometry onto the panes.
//
// Resize goes through *pane.Pane and never through backend.Resize: only the Pane
// resizes the PTY, and emulator-first. Geometry is layout's, never recomputed
// here.
func (m *refManager) applyGeometry(s *refSession) {
	m.mu.Lock()
	rects := s.tree.Geometry(s.outerLocked())
	type job struct {
		p    *pane.Pane
		c, r int
	}
	jobs := make([]job, 0, len(rects))
	for id, r := range rects {
		rp, ok := s.panes[id]
		if !ok || r.Width < 1 || r.Height < 1 {
			continue
		}
		jobs = append(jobs, job{rp.p, r.Width, r.Height})
	}
	m.mu.Unlock()
	for _, j := range jobs {
		_ = j.p.Resize(j.c, j.r)
	}
}

func (m *refManager) Focus(_ context.Context, id session.ID, p session.PaneID) error {
	m.mu.Lock()
	s, err := m.lookup(id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	err = s.tree.SetFocus(p)
	m.mu.Unlock()
	if err == nil {
		m.publish(s, session.Event{Kind: session.EventLayout, Session: id})
	}
	return err
}

func (m *refManager) Zoom(_ context.Context, id session.ID, p session.PaneID, zoom bool) error {
	m.mu.Lock()
	s, err := m.lookup(id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if zoom {
		err = s.tree.Zoom(p)
	} else {
		s.tree.Unzoom()
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.applyGeometry(s)
	m.publish(s, session.Event{Kind: session.EventLayout, Session: id})
	return nil
}

func (m *refManager) Snapshot(_ context.Context, id session.ID, p session.PaneID, scrollbackLines int) ([]byte, error) {
	rp, err := m.paneOf(id, p)
	if err != nil {
		return nil, err
	}
	b := rp.p.Backend()
	var snap *pane.Snapshot
	if w, ok := b.(interface {
		SnapshotWindow(int) (*pane.Snapshot, error)
	}); ok {
		snap, err = w.SnapshotWindow(scrollbackLines)
	} else {
		snap, err = b.Snapshot()
	}
	if err != nil {
		return nil, err
	}
	return pane.EncodeSnapshot(snap)
}

func (m *refManager) Backend(id session.ID, p session.PaneID) (pane.PaneBackend, bool) {
	rp, err := m.paneOf(id, p)
	if err != nil {
		return nil, false
	}
	return rp.p.Backend(), true
}

// refSubBuffer is how many events a subscriber may fall behind by before its
// events are dropped.
//
// CONTRACT 4: the fan-out is buffered and LOSSY, never blocking. A subscriber
// that cannot keep up loses events and is expected to repaint from Snapshot; it
// may not apply backpressure to the pane's output pump, because that is one
// wedged client freezing the user's agent. Lossy is only half the contract: the
// subscriber that lost events is TOLD, with one [session.EventResync] per gap,
// because a client painting a stale grid it believes is current is a worse
// failure than a visible repaint.
const refSubBuffer = 128

func (m *refManager) Subscribe(_ context.Context, id session.ID) (<-chan session.Event, func(), error) {
	m.mu.Lock()
	s, err := m.lookup(id)
	if err != nil {
		m.mu.Unlock()
		return nil, nil, err
	}
	sub := &refSub{ch: make(chan session.Event, refSubBuffer)}
	s.subs[sub] = struct{}{}
	m.mu.Unlock()

	// cancel is safe to call twice, per the interface, and — the part that is
	// easy to get wrong and that -race caught here — it closes the channel under
	// the SAME lock publish sends under. Removing the subscriber from the set and
	// then closing its channel outside the lock races a pane goroutine that
	// already took a snapshot of the set: it sends on a closed channel and panics
	// inside the output pump, which takes the agent down with it.
	cancel := func() {
		sub.once.Do(func() {
			m.mu.Lock()
			delete(s.subs, sub)
			close(sub.ch)
			m.mu.Unlock()
		})
	}
	return sub.ch, cancel, nil
}

func (m *refManager) publish(s *refSession, ev session.Event) {
	// The lock is held across the sends on purpose: every send here is
	// non-blocking, so this cannot be the thing that stalls a pane, and holding
	// it is what makes "closed" and "sent to" mutually exclusive.
	m.mu.Lock()
	defer m.mu.Unlock()
	for sub := range s.subs {
		if sub.pending {
			// Still in a gap: the marker goes first, in order, so the client
			// cannot mistake which side of the gap the following bytes are on.
			select {
			case sub.ch <- session.Event{Kind: session.EventResync, Session: ev.Session, Pane: ev.Pane}:
				sub.pending = false
			default:
				sub.dropped.Add(1)
				continue
			}
		}
		select {
		case sub.ch <- ev:
		default:
			// Dropped on purpose, and REPORTED on purpose. See CONTRACT 4.
			sub.dropped.Add(1)
			sub.pending = true
		}
	}
}

// Close stops the Manager's own goroutines and leaves every pane running, per
// the package contract. Only Kill and ClosePane end a pane.
func (m *refManager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	close(m.stop)
	m.mu.Unlock()
	m.wg.Wait()
	return nil
}

var _ session.Manager = (*refManager)(nil)
