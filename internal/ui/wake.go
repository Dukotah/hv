package ui

import (
	"context"
	"errors"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/session"
)

// Repaint on output, not on a tick (#14).
//
// The paint pass used to ask every visible pane for its Damage on every 33ms
// tick, so ten idle agents cost three hundred Damage calls a second for
// nothing, and new output waited for the next tick. paneWatch subscribes to
// each visible session and turns its events into two things:
//
//   - a set of panes with something to paint, so repaint asks only those for
//     Damage, and an idle screen asks none;
//   - a wakeup, so a frame is drawn as soon as output arrives rather than up
//     to a tick later.
//
// It never touches Event.Data, which is only valid while the sender waits. The
// bytes are not needed: the Mux and the daemon client both feed a pane's
// emulator BEFORE they publish its output event, so by the time the pane is
// marked, its grid already holds what the event announced.
//
// The tick stays, as a floor and for the periodic sync. Anything the events
// cannot vouch for is polled exactly as before: a session whose Subscribe
// failed or whose stream ended, and a session that reported a gap
// (EventResync) or a change of shape, for the next frame.

// paneKey names one pane of one session.
type paneKey struct {
	sid session.ID
	id  session.PaneID
}

// paneWatch is shared by the UI goroutine and one pump goroutine per session.
type paneWatch struct {
	mu      sync.Mutex
	subs    map[session.ID]func() // cancel functions, one per watched session
	dirty   map[paneKey]bool      // panes with output since the last frame
	touched map[session.ID]bool   // sessions to poll whole, for one frame
	poll    map[session.ID]bool   // sessions whose events cannot be trusted
	layout  bool                  // re-read Info on the next wake, independently of paint
	waiting bool                  // a waitCmd is outstanding
	wake    chan struct{}         // capacity 1: "something happened"
	done    chan struct{}
	closed  bool
	// float marks the overseer panel's watch; see paneWakeMsg.
	float bool
}

func newPaneWatch() *paneWatch {
	return &paneWatch{
		subs:    map[session.ID]func(){},
		dirty:   map[paneKey]bool{},
		touched: map[session.ID]bool{},
		poll:    map[session.ID]bool{},
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
}

// watch makes the set of subscribed sessions exactly ids: new ones are
// subscribed, ones no longer on screen are cancelled. A session that cannot be
// subscribed is polled.
func (w *paneWatch) watch(mgr session.Manager, ids []session.ID) {
	if w == nil || mgr == nil {
		return
	}
	want := make(map[session.ID]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	for id, cancel := range w.subs {
		if !want[id] {
			cancel()
			delete(w.subs, id)
			delete(w.poll, id)
		}
	}
	var fresh []session.ID
	for id := range want {
		if _, ok := w.subs[id]; !ok {
			fresh = append(fresh, id)
		}
	}
	w.mu.Unlock()

	for _, id := range fresh {
		ch, cancel, err := subscribe(mgr, id)
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			return
		}
		if err != nil || ch == nil {
			// Remembered with a no-op cancel so it is not retried every sync,
			// and polled so it is never frozen.
			w.subs[id] = func() {}
			w.poll[id] = true
			w.mu.Unlock()
			continue
		}
		w.subs[id] = cancel
		// The first frame after subscribing cannot know what changed before.
		w.touched[id] = true
		w.mu.Unlock()
		go w.pump(id, ch)
	}
}

// subscribe calls Subscribe with a recover, because it runs on the Update path
// where a panicking Manager would take the user's shell with it.
func subscribe(mgr session.Manager, id session.ID) (ch <-chan session.Event, cancel func(), err error) {
	defer func() {
		if r := recover(); r != nil {
			ch, cancel, err = nil, nil, errors.New("subscribe panicked")
		}
	}()
	return mgr.Subscribe(context.Background(), id)
}

// pump turns one session's events into marks. When the stream ends, the
// session falls back to polling rather than silently freezing.
func (w *paneWatch) pump(sid session.ID, ch <-chan session.Event) {
	for ev := range ch {
		w.mu.Lock()
		switch ev.Kind {
		case session.EventPaneOutput:
			w.dirty[paneKey{sid, ev.Pane}] = true
		default:
			// A gap, an exit or a new shape: everything in the session may
			// have changed, so the next frame polls all of it.
			w.touched[sid] = true
			if ev.Kind == session.EventLayout || ev.Kind == session.EventResync {
				w.layout = true
			}
		}
		w.mu.Unlock()
		w.signal()
	}
	w.mu.Lock()
	if _, ok := w.subs[sid]; ok && !w.closed {
		w.poll[sid] = true
	}
	w.mu.Unlock()
	w.signal()
}

// takeLayout consumes layout changes on the Update path. A paint may
// already have drained the damage marks before this wake is delivered.
func (w *paneWatch) takeLayout() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	changed := w.layout
	w.layout = false
	return changed
}

func (w *paneWatch) signal() {
	select {
	case w.wake <- struct{}{}:
	default: // a wakeup is already pending; one frame covers both
	}
}

// paneFrame is what one paint pass may read: taken once, at its start.
type paneFrame struct {
	known   map[session.ID]bool // sessions with a live subscription
	dirty   map[paneKey]bool
	touched map[session.ID]bool
	poll    map[session.ID]bool
}

// frame hands the marks to a paint pass and clears them. Marks that arrive
// after this are for the next frame; the emulator was fed before the mark, so a
// Damage call made now cannot miss what a later mark announces.
func (w *paneWatch) frame() *paneFrame {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	f := &paneFrame{
		known: make(map[session.ID]bool, len(w.subs)), dirty: w.dirty, touched: w.touched,
		poll: make(map[session.ID]bool, len(w.poll)),
	}
	for id := range w.subs {
		f.known[id] = true
	}
	for id := range w.poll {
		f.poll[id] = true
	}
	w.dirty = map[paneKey]bool{}
	w.touched = map[session.ID]bool{}
	return f
}

// needs reports whether a pane must be asked for Damage this frame. A nil frame
// (no watch at all) means poll everything, as before.
func (f *paneFrame) needs(sid session.ID, id session.PaneID) bool {
	if f == nil {
		return true
	}
	// A session the watch is not subscribed to is not vouched for, so it is
	// polled like one whose events cannot be trusted.
	if !f.known[sid] || f.poll[sid] || f.touched[sid] {
		return true
	}
	return f.dirty[paneKey{sid, id}]
}

// paneWakeMsg is a frame's worth of "something happened". float says it
// came from the overseer panel's watch (overseer.go) rather than the pane
// view's, since the two keep separate clocks.
type paneWakeMsg struct{ float bool }

// waitCmd waits for the next wakeup. At most one is outstanding, so entering
// the pane view twice does not double the frames.
func (w *paneWatch) waitCmd() tea.Cmd {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.waiting || w.closed {
		w.mu.Unlock()
		return nil
	}
	w.waiting = true
	w.mu.Unlock()
	return func() tea.Msg {
		select {
		case <-w.wake:
		case <-w.done:
		}
		w.mu.Lock()
		w.waiting = false
		float := w.float
		w.mu.Unlock()
		return paneWakeMsg{float: float}
	}
}

// close cancels every subscription and releases a waiting waitCmd.
func (w *paneWatch) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	for id, cancel := range w.subs {
		cancel()
		delete(w.subs, id)
	}
	close(w.done)
}
