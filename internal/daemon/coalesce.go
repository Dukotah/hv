package daemon

import (
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// Event coalescing for [Server.Broadcast].
//
// A hook storm — an agent running a burst of tools, a resize drag — produces a
// run of events that each only say "this changed, look again". Sending every
// one to every client spends socket writes and client repaints on states that
// were already stale when they arrived. The coalescer merges those per key
// over a short window, keeping the latest.
//
// The rules, each pinned by a test in coalesce_test.go:
//
//   - Only kinds that say "something changed" are merged: [EventPaneState]
//     (keyed by session and pane, so one pane's state never replaces
//     another's) and [EventLayout] (keyed by session; the client re-reads the
//     whole session either way). Every other kind carries data a client needs
//     in order — output bytes and their Seq, an exit, a close, a resync — and
//     is never merged or delayed.
//   - Leading edge: the first event for a key that has been quiet for
//     [CoalesceWindow] is sent at once. A lone event gets no added latency.
//   - Inside the window, later events for the key replace the one held, and
//     the held one is sent when the window closes: at most [CoalesceWindow]
//     after it arrived. The final state is never lost, only its predecessors.
//   - A transition INTO needs_input (the pane's last sent state was anything
//     else) is never held: it is sent at once. That is the state a human is
//     being waited on for, and it must not wait on a timer.
//   - Nothing is reordered. Held events keep the slot of their key's first
//     arrival, and anything sent at once — a needs_input, a leading edge, a
//     kind that is never merged — first flushes everything held, in order. So
//     the order clients see is the arrival order with superseded events
//     removed, across sessions as well as within one.
//
// The coalescer only decides WHAT to send and WHEN; emit must not block (the
// server's emit enqueues onto each client's bounded queue), because emit runs
// under the coalescer's lock — that lock is what keeps the order.

// CoalesceWindow is how long a change-only event may be held so that later
// events for the same pane (or, for layout, the same session) can replace it.
// It is also the most latency coalescing can add to any event; a transition
// into needs_input, and the first event after a quiet spell, get none.
const CoalesceWindow = 50 * time.Millisecond

// coalesceSweepAt is how many quiet-window records the coalescer keeps before
// it sweeps the expired ones. Forgetting one is harmless: the next event for
// that key is simply treated as a leading edge.
const coalesceSweepAt = 512

type coalesceKey struct {
	session string
	kind    EventKind
	pane    string
}

type heldEvent struct {
	key       coalesceKey
	sessionID string
	kind      EventKind
	payload   any
}

type coalescer struct {
	window    time.Duration
	now       func() time.Time
	afterFunc func(time.Duration, func()) (stop func() bool)
	emit      func(sessionID string, kind EventKind, payload any)

	mu sync.Mutex
	// quietUntil is when each key's window closes. A key past it is quiet.
	quietUntil map[coalesceKey]time.Time
	// lastState is the last pane.state SENT for a key, to recognise a
	// transition into needs_input.
	lastState map[coalesceKey]fleet.State
	held      []heldEvent         // first-arrival order
	heldAt    map[coalesceKey]int // key -> index in held
	stopTimer func() bool         // nil when no flush is armed
	closed    bool
}

func newCoalescer(window time.Duration, now func() time.Time,
	afterFunc func(time.Duration, func()) (stop func() bool),
	emit func(sessionID string, kind EventKind, payload any)) *coalescer {
	if afterFunc == nil {
		afterFunc = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	return &coalescer{
		window:     window,
		now:        now,
		afterFunc:  afterFunc,
		emit:       emit,
		quietUntil: map[coalesceKey]time.Time{},
		lastState:  map[coalesceKey]fleet.State{},
		heldAt:     map[coalesceKey]int{},
	}
}

// coalescable reports the key for a change-only event, or false for a kind
// that must go out as it is, in order.
func coalescable(sessionID string, kind EventKind, payload any) (coalesceKey, bool) {
	switch kind {
	case EventPaneState:
		var pane string
		switch p := payload.(type) {
		case *PaneStateEvent:
			if p == nil {
				return coalesceKey{}, false
			}
			pane = p.PaneID
		case PaneStateEvent:
			pane = p.PaneID
		default:
			// A payload this code cannot key by pane could merge two panes'
			// states into one. Send it as it is.
			return coalesceKey{}, false
		}
		return coalesceKey{session: sessionID, kind: kind, pane: pane}, true
	case EventLayout:
		return coalesceKey{session: sessionID, kind: kind}, true
	}
	return coalesceKey{}, false
}

func paneState(payload any) fleet.State {
	switch p := payload.(type) {
	case *PaneStateEvent:
		if p != nil {
			return p.State
		}
	case PaneStateEvent:
		return p.State
	}
	return ""
}

// submit takes one event. It never blocks beyond emit, which must not block.
func (c *coalescer) submit(sessionID string, kind EventKind, payload any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		c.emit(sessionID, kind, payload)
		return
	}
	key, ok := coalescable(sessionID, kind, payload)
	if !ok {
		c.flushLocked()
		c.emit(sessionID, kind, payload)
		if kind == EventSessionClosed {
			c.forgetSessionLocked(sessionID)
		}
		return
	}
	now := c.now()
	urgent := kind == EventPaneState &&
		paneState(payload) == fleet.StateNeedsInput &&
		c.lastState[key] != fleet.StateNeedsInput
	if urgent || !now.Before(c.quietUntil[key]) {
		// Send now. Whatever is held arrived first, so it goes first.
		c.flushLocked()
		c.sendLocked(key, sessionID, kind, payload, now)
		c.sweepLocked(now)
		return
	}
	if i, ok := c.heldAt[key]; ok {
		c.held[i].sessionID, c.held[i].payload = sessionID, payload
		return
	}
	c.heldAt[key] = len(c.held)
	c.held = append(c.held, heldEvent{key: key, sessionID: sessionID, kind: kind, payload: payload})
	if c.stopTimer == nil {
		// The first held event has the earliest deadline of anything that
		// will be held before this flush, and the flush sends everything.
		// So no event waits longer than the window after it arrived.
		c.stopTimer = c.afterFunc(c.quietUntil[key].Sub(now), c.fire)
	}
}

func (c *coalescer) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopTimer = nil
	c.flushLocked()
}

// flushLocked sends everything held, in first-arrival order, and starts a new
// window for each key it sent.
func (c *coalescer) flushLocked() {
	if c.stopTimer != nil {
		c.stopTimer()
		c.stopTimer = nil
	}
	if len(c.held) == 0 {
		return
	}
	now := c.now()
	for _, h := range c.held {
		c.sendLocked(h.key, h.sessionID, h.kind, h.payload, now)
	}
	c.held = c.held[:0]
	clear(c.heldAt)
}

func (c *coalescer) sendLocked(key coalesceKey, sessionID string, kind EventKind, payload any, now time.Time) {
	c.quietUntil[key] = now.Add(c.window)
	if kind == EventPaneState {
		c.lastState[key] = paneState(payload)
	}
	c.emit(sessionID, kind, payload)
}

// sweepLocked forgets windows that closed long enough ago to be irrelevant, so
// a long-lived daemon does not keep one record per pane it ever saw.
func (c *coalescer) sweepLocked(now time.Time) {
	if len(c.quietUntil) < coalesceSweepAt {
		return
	}
	for k, t := range c.quietUntil {
		if _, held := c.heldAt[k]; held || now.Before(t) {
			continue
		}
		delete(c.quietUntil, k)
		delete(c.lastState, k)
	}
}

func (c *coalescer) forgetSessionLocked(sessionID string) {
	for k := range c.quietUntil {
		if k.session == sessionID {
			delete(c.quietUntil, k)
			delete(c.lastState, k)
		}
	}
}

// close flushes what is held and makes every later submit go straight
// through, so nothing is held past shutdown.
func (c *coalescer) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushLocked()
	c.closed = true
}
