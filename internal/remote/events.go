package remote

// events.go is the client half of the no-backpressure rule.
//
// The chain from a remote pane's PTY to this process's renderer is:
//
//	pane -> session.Mux fan-out -> daemon attachment queue -> socket ->
//	daemon.Client.Events -> THIS PUMP -> per-subscriber queue -> Console
//
// Every link before the pump already drops rather than block, and signals the
// drop (EventResync, or daemon.Client.Dropped). This link keeps the same
// promise in both directions: the pump never blocks on a subscriber, and it
// never blocks on the network, because a stalled pump means the client's event
// buffer overflows and the whole session appears to freeze.

import (
	"context"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
)

// sub is one subscriber's queue. Every method is called with the Manager's
// mutex held, which is what makes "set the flag, then emit exactly one marker"
// safe without a second lock, and what makes closing the channel safe: all
// sends happen under the lock the close happens under.
type sub struct {
	ch chan session.Event
	// pending is set when a send was dropped, so the NEXT successful send is
	// the resync marker: the client learns about the gap before it is handed
	// any more bytes.
	pending bool
	closed  bool
}

func (s *sub) send(ev session.Event) {
	if s.closed {
		return
	}
	if s.pending {
		select {
		case s.ch <- session.Event{Kind: session.EventResync, Session: ev.Session, Pane: ev.Pane}:
			s.pending = false
		default:
			return
		}
	}
	select {
	case s.ch <- ev:
	default:
		s.pending = true
	}
}

func (s *sub) closeStream() {
	if s.closed {
		return
	}
	s.closed = true
	close(s.ch)
}

// Subscribe returns a session's event stream, translated from the daemon's.
//
// THE RULE: a slow or dead subscriber is never allowed to apply backpressure.
// Its events are dropped and it is told with [session.EventResync] so it can
// repaint from the mirror, exactly as [session.Mux] does. The returned channel
// is closed when the subscription ends — by the cancel function, by ctx, by the
// session closing, by the connection dropping, or by Close — so a client
// ranging over it exits rather than hanging. Cancel is safe to call twice.
func (m *Manager) Subscribe(ctx context.Context, id session.ID) (<-chan session.Event, func(), error) {
	if err := m.guard(ctx); err != nil {
		return nil, nil, err
	}
	// Attaching is what makes the daemon push this session's events down the
	// socket at all, and it is a round trip, so it happens before any lock.
	if err := m.ensureAttached(ctx, id); err != nil {
		return nil, nil, err
	}

	s := &sub{ch: make(chan session.Event, m.opt.SubscriberBuffer)}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, ErrClosed
	}
	m.nextSub++
	key := m.nextSub
	if m.subs[id] == nil {
		m.subs[id] = map[uint64]*sub{}
	}
	m.subs[id][key] = s
	m.mu.Unlock()

	stop := make(chan struct{})
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			close(stop)
			m.mu.Lock()
			if set := m.subs[id]; set != nil {
				if cur, ok := set[key]; ok && cur == s {
					delete(set, key)
				}
				if len(set) == 0 {
					delete(m.subs, id)
				}
			}
			s.closeStream()
			m.mu.Unlock()
		})
	}
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				cancel()
			case <-stop:
			case <-m.stop:
				cancel()
			}
		}()
	}
	return s.ch, cancel, nil
}

// emit fans one event out to a session's subscribers. Non-blocking by
// construction: see [sub.send].
func (m *Manager) emit(ev session.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.subs[ev.Session] {
		s.send(ev)
	}
}

// ensureAttached attaches this connection to a session once.
//
// It attaches with NO viewport (zero cols and rows). Attaching must not clamp a
// session to this client's size before the client has said what its size is —
// the daemon applies the smallest-attached-viewport rule across clients, and
// [Manager.Resize] is how this one joins in.
func (m *Manager) ensureAttached(ctx context.Context, id session.ID) error {
	m.attachMu.Lock()
	defer m.attachMu.Unlock()
	return m.attachLocked(ctx, id)
}

// attachLocked is ensureAttached with attachMu already held.
func (m *Manager) attachLocked(ctx context.Context, id session.ID) error {
	m.mu.Lock()
	_, have := m.attach[id]
	m.mu.Unlock()
	if have {
		return nil
	}
	res, err := m.c.Attach(ctx, daemon.AttachRequest{SessionID: string(id)})
	if err != nil {
		return m.callErr(err, id, "")
	}
	info := m.sessionInfo(res.Session)
	m.mu.Lock()
	if m.closed {
		// Close already took the attachments it knew about; this one landed
		// after it, so recording it would leave the daemon holding an
		// attachment — and the viewport hanging off it — for a Manager nobody
		// will ever close again. Give it back here instead of leaking it.
		m.mu.Unlock()
		dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := m.c.Detach(dctx, res.AttachID); err != nil {
			m.log.Debug("detaching a late attach failed", "attach", res.AttachID, "err", err)
		}
		return ErrClosed
	}
	m.attach[id] = res.AttachID
	m.rememberLocked(info)
	m.mu.Unlock()
	return nil
}

// ---------------------------------------------------------------------------
// The pump
// ---------------------------------------------------------------------------

func (m *Manager) pump() {
	defer close(m.pumpDone)
	events := m.c.Events()
	for {
		select {
		case <-m.stop:
			return
		case ev, ok := <-events:
			if !ok {
				m.connectionLost()
				return
			}
			m.checkDropped()
			m.dispatch(ev)
			m.handled.Add(1)
		}
	}
}

// checkDropped notices the client's OWN event buffer overflowing.
//
// daemon.Client drops events silently rather than stall its read loop (which
// would stall every pending response), and counts them. Nobody else reports
// that gap: a mirror that never hears about it paints a hole forever. The gap
// cannot be attributed to one pane, so every mirror is suspect.
func (m *Manager) checkDropped() {
	n := m.c.Dropped()
	m.mu.Lock()
	grew := n > m.lastDropped
	m.lastDropped = n
	m.mu.Unlock()
	if grew {
		m.staleAll("", "the client's event buffer overflowed")
	}
}

func (m *Manager) dispatch(ev daemon.Event) {
	switch ev.Kind {
	case daemon.EventPaneOutput:
		var p daemon.PaneOutputEvent
		if err := daemon.UnmarshalPayload(ev.Payload, &p); err != nil {
			m.log.Debug("undecodable pane.output event", "err", err)
			return
		}
		sid, pid := session.ID(p.SessionID), session.PaneID(p.PaneID)
		if mi := m.mirrorFor(sid, pid); mi != nil {
			mi.apply(&p)
		}
		m.emit(session.Event{Kind: session.EventPaneOutput, Session: sid, Pane: pid, Data: p.Data})

	case daemon.EventPaneExit:
		var p daemon.PaneExitEvent
		if err := daemon.UnmarshalPayload(ev.Payload, &p); err != nil {
			m.log.Debug("undecodable pane.exit event", "err", err)
			return
		}
		sid, pid := session.ID(p.SessionID), session.PaneID(p.PaneID)
		// The mirror is KEPT. A pane that exited still has a final screen, and
		// that screen is usually the reason the user came looking.
		m.notePaneExit(sid, pid, p.ExitErr, p.ExitCode)
		m.emit(session.Event{
			Kind: session.EventPaneExit, Session: sid, Pane: pid,
			ExitErr: p.ExitErr, ExitCode: p.ExitCode,
		})

	case daemon.EventLayout:
		var p daemon.LayoutEvent
		if err := daemon.UnmarshalPayload(ev.Payload, &p); err != nil {
			m.log.Debug("undecodable layout event", "err", err)
			return
		}
		sid := session.ID(p.SessionID)
		// Geometry is re-read from the session rather than carried on the
		// event, which is what session.EventLayout tells a client to do. The
		// read is a round trip, so it happens off the pump.
		m.refreshAsync(sid)
		m.emit(session.Event{Kind: session.EventLayout, Session: sid, Pane: session.PaneID(p.PaneID)})

	case daemon.EventResync:
		var p daemon.ResyncEvent
		if err := daemon.UnmarshalPayload(ev.Payload, &p); err != nil {
			m.log.Debug("undecodable resync event", "err", err)
			return
		}
		sid := session.ID(p.SessionID)
		if p.PaneID != "" {
			if mi := m.mirrorFor(sid, session.PaneID(p.PaneID)); mi != nil {
				mi.markStale("the daemon dropped output for this pane")
			} else {
				// No mirror to repaint, but a subscriber still needs to know.
				m.emit(session.Event{Kind: session.EventResync, Session: sid, Pane: session.PaneID(p.PaneID)})
			}
			return
		}
		// Session-wide: every pane is suspect, as ResyncEvent documents.
		m.staleAll(sid, "the daemon dropped output for this session")
		m.emit(session.Event{Kind: session.EventResync, Session: sid})

	case daemon.EventSessionClosed:
		var p daemon.SessionClosedEvent
		if err := daemon.UnmarshalPayload(ev.Payload, &p); err != nil {
			m.log.Debug("undecodable session.closed event", "err", err)
			return
		}
		sid := session.ID(p.SessionID)
		m.emit(session.Event{Kind: session.EventSessionClosed, Session: sid})
		m.forgetSession(sid)
		m.closeSubs(sid)

	case daemon.EventShuttingDown:
		// The daemon is going away of its own accord. That is a connection
		// ending, not panes exiting, and the Events channel closing right after
		// is what ends the pump. Nothing is reported as exited here.
		m.log.Debug("the daemon is shutting down")

	case daemon.EventPaneState:
		// Agent state (the Inbox signal) has no session.Event kind, so there is
		// nothing to translate it into. Dropped deliberately rather than
		// smuggled onto another kind.

	default:
		m.log.Debug("unknown daemon event kind", "kind", string(ev.Kind))
	}
}

// connectionLost is the end of the stream.
//
// Subscribers' channels are closed because the subscription genuinely cannot
// deliver anything else, and a UI blocked on a channel that will never speak
// again is worse than one that sees the stream end. What is NOT done here is
// the important half: no pane is marked exited, no mirror is dropped, and no
// session is forgotten, so List, Get and Backend keep answering from the last
// known state.
func (m *Manager) connectionLost() {
	err := m.c.Err()
	m.log.Debug("the daemon connection ended", "err", err)
	m.mu.Lock()
	subs := m.subs
	m.subs = map[session.ID]map[uint64]*sub{}
	for _, set := range subs {
		for _, s := range set {
			s.closeStream()
		}
	}
	m.attach = map[session.ID]string{}
	m.mu.Unlock()
}

func (m *Manager) closeSubs(id session.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.subs[id] {
		s.closeStream()
	}
	delete(m.subs, id)
}

func (m *Manager) notePaneExit(id session.ID, p session.PaneID, exitErr string, exitCode int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, ok := m.known[id]
	if !ok {
		return
	}
	panes := make([]session.PaneInfo, len(info.Panes))
	copy(panes, info.Panes)
	for i := range panes {
		if panes[i].ID == p {
			panes[i].Exited = true
			panes[i].ExitErr = exitErr
			panes[i].ExitCode = exitCode
			if panes[i].ExitedAt.IsZero() {
				// The exit event carries no time; when this client heard
				// of it is within a frame of when it happened.
				panes[i].ExitedAt = time.Now()
			}
		}
	}
	info.Panes = panes
	m.known[id] = info
}

// refreshAsync re-reads one session off the pump, at most one call in flight
// per session: a burst of layout events must not become a burst of round trips.
func (m *Manager) refreshAsync(id session.ID) {
	m.mu.Lock()
	if m.closed || m.refreshing[id] {
		m.mu.Unlock()
		return
	}
	m.refreshing[id] = true
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.refreshing, id)
			m.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		info, err := m.Get(ctx, id)
		if err != nil {
			m.log.Debug("refreshing a session after a layout change failed", "session", id, "err", err)
			return
		}
		m.resizeMirrors(info)
	}()
}

// resizeMirrors brings a mirror back in line when the daemon resized its pane.
//
// The mirror is NOT resized locally and then kept: it is marked stale, so the
// grid comes back from a snapshot taken at the new size. Reflowing a copy of a
// grid is a second guess at what the daemon's emulator did with the same bytes,
// and the two answers differ the moment a line wraps.
func (m *Manager) resizeMirrors(info session.Info) {
	type pending struct {
		mi   *mirror
		cols int
		rows int
	}
	var todo []pending
	m.mu.Lock()
	for _, p := range info.Panes {
		mi, ok := m.mirrors[paneKey{info.ID, p.ID}]
		if !ok || p.Cols < 1 || p.Rows < 1 {
			continue
		}
		todo = append(todo, pending{mi, p.Cols, p.Rows})
	}
	m.mu.Unlock()
	for _, t := range todo {
		cols, rows := t.mi.vt.Size()
		if cols != t.cols || rows != t.rows {
			t.mi.markStale("the daemon resized this pane")
		}
	}
}

// settleEvents waits until every event the client had queued by now has been
// dispatched, or gives up after a short bound.
//
// A snapshot response and the output events before it arrive on one connection
// in order, but the response wakes the resync loop directly while the events
// sit in the pump's queue. Without this, a chunk the snapshot already contains
// could still be waiting there when the mirror left resync, and was then
// painted a second time on top of it — a duplicated line that stayed until the
// next resync. On Linux the pump usually won the race; on Windows it reliably
// lost it.
func (m *Manager) settleEvents(stop <-chan struct{}) {
	target := m.c.Delivered()
	deadline := time.NewTimer(250 * time.Millisecond)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for m.handled.Load() < target {
		select {
		case <-stop:
			return
		case <-m.stop:
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// ReleaseViewport gives this client's viewport for one session back, so the
// daemon lays the session out at the next-smallest client's viewport, or at its
// base size when no other client holds one. It is how the Console's overseer
// panel hands the overseer back at its old size when the panel closes
// (internal/ui.ViewportReleaser). The client name is ignored, as in Resize: on
// the wire a connection is the client.
//
// The wire has no verb for this. pane.resize refuses a zero size, and the
// daemon gives a viewport back only when the attachment holding it ends. So
// this detaches, and then, if anything in this process still listens to the
// session, attaches again with no viewport, which holds none.
//
// The new attachment numbers its output from one again, which a mirror cannot
// tell from a stream it already applied. So this session's mirrors are dropped
// rather than kept: the next Backend call seeds a fresh one from a snapshot,
// and subscribers are sent EventResync so they repaint from it. A session this
// client never attached to holds no viewport here, because Resize attaches
// first, and there is nothing to do.
func (m *Manager) ReleaseViewport(ctx context.Context, id session.ID, _ string) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	m.attachMu.Lock()
	defer m.attachMu.Unlock()
	m.mu.Lock()
	aid, have := m.attach[id]
	m.mu.Unlock()
	if !have {
		return nil
	}
	if err := m.c.Detach(ctx, aid); err != nil {
		return m.callErr(err, id, "")
	}
	m.mu.Lock()
	delete(m.attach, id)
	var gone []*mirror
	for k, mi := range m.mirrors {
		if k.s == id {
			gone = append(gone, mi)
			delete(m.mirrors, k)
		}
	}
	listening := len(m.subs[id]) > 0
	m.mu.Unlock()
	for _, mi := range gone {
		mi.close()
	}
	if listening {
		if err := m.attachLocked(ctx, id); err != nil {
			return err
		}
	}
	m.emit(session.Event{Kind: session.EventResync, Session: id})
	return nil
}
