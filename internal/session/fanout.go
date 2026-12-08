package session

// fanout.go is the part of this package that a naive multiplexer gets wrong.
//
// A pane's output pump is on the agent's critical path: whatever is downstream
// of it, the PTY must never wait. So a subscriber gets a buffered channel of its
// own and NOTHING blocks on it. When a subscriber falls behind, its events are
// dropped and it is told — never the other way round.
//
// How the drop is conveyed: [EventResync]. The frozen Event struct has no
// "dropped" field and session.go's exported API is not this lane's to change, so
// the signal is an additional event KIND, which is purely additive: a client
// that receives EventResync has lost output for that pane and must repaint from
// Manager.Snapshot. One marker is emitted per gap, not per dropped event, and it
// is emitted to the subscriber's own channel in order, so a client cannot
// mistake which side of the gap the following bytes are on.

import (
	"context"
	"fmt"
	"sync"
)

// EventResync means the subscriber lost events — its own channel overflowed, or
// a pane's output was dropped before the fan-out saw it — and must repaint the
// pane from [Manager.Snapshot]. Pane is the pane that lost output, or empty when
// the gap is session-wide.
//
// It is the Subscribe contract's "tell it, so it can repaint from Snapshot",
// expressed as a kind because Event itself is frozen.
const EventResync EventKind = "resync"

// sub is one subscriber's queue.
//
// Every method is called with its session's mu held, which is what makes the
// "set the flag, then emit exactly one marker" sequence safe without a second
// lock, and what makes closing the channel safe: all sends happen under the same
// lock that the close does.
type sub struct {
	ch chan Event
	// pending is set when a send was dropped. The next successful send is the
	// resync marker, so the client learns about the gap before it is handed any
	// more bytes.
	pending bool
	closed  bool
	// stop is closed by the cancel function, which releases the context watcher.
	stop     chan struct{}
	stopOnce sync.Once
}

// send queues one event, dropping it if the subscriber is behind.
func (s *sub) send(ev Event) {
	if s.closed {
		return
	}
	if s.pending {
		select {
		case s.ch <- Event{Kind: EventResync, Session: ev.Session, Pane: ev.Pane}:
			s.pending = false
		default:
			// Still no room: stay in the gap and drop this one too.
			return
		}
	}
	select {
	case s.ch <- ev:
	default:
		s.pending = true
	}
}

func (s *sub) close() {
	if s.closed {
		return
	}
	s.closed = true
	close(s.ch)
	s.stopOnce.Do(func() { close(s.stop) })
}

// publishLocked fans one event out to every subscriber. It is non-blocking by
// construction: see [sub.send].
func (s *sess) publishLocked(ev Event) {
	for _, sb := range s.subs {
		sb.send(ev)
	}
}

// Subscribe implements [Manager].
//
// The returned channel is closed when the subscription ends — by the cancel
// function, by ctx, by Kill or by Mux.Close — so a client ranging over it exits
// rather than hanging. Cancel is safe to call any number of times.
func (m *Mux) Subscribe(ctx context.Context, id ID) (<-chan Event, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s, err := m.session(id)
	if err != nil {
		return nil, nil, err
	}

	sb := &sub{
		ch:   make(chan Event, m.opt.SubscriberBuffer),
		stop: make(chan struct{}),
	}

	s.mu.Lock()
	if s.killed {
		s.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	s.nextSub++
	key := s.nextSub
	s.subs[key] = sb
	s.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			s.mu.Lock()
			if cur, ok := s.subs[key]; ok && cur == sb {
				delete(s.subs, key)
			}
			sb.close()
			s.mu.Unlock()
		})
	}

	// One watcher per subscription, released by cancel (or by close, which
	// closes stop too), so a cancelled or killed subscription leaks nothing.
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				cancel()
			case <-sb.stop:
			}
		}()
	}
	return sb.ch, cancel, nil
}
