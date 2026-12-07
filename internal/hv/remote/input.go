package remote

import (
	"context"
	"errors"
	"time"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// inputForwarder is the backend a Console is handed for a daemon-owned pane.
//
// It exists because of a bug that shipped: Backend used to return the mirror's
// own emulator. Painting from it was right. Typing into it was not — SendKey,
// SendMouse and Paste encoded the event into the MIRROR's input pipe, which
// drainInput throws away by design, so every key a user typed into an attached
// pane went nowhere and nothing said so. `hv new` showed a live agent that
// could not be spoken to.
//
// So the two halves are split here. Everything that READS (Cell, Cursor,
// Damage, Size, ...) is the embedded mirror, unchanged. Everything that SENDS
// goes to the daemon as an event, and the daemon's backend — the one attached
// to the real PTY, the only one that knows for certain which keyboard and mouse
// modes the program set — does the encoding. Paste rides pane.write with
// Bracketed set, so the sanitiser stays on the one path it has always been on.
//
// Sends are queued and delivered by one goroutine, for two reasons. Order: keys
// must reach the agent in the order they were typed, and concurrent calls would
// not promise that. And the caller is the UI's Update loop, which must never
// block on a daemon that has gone slow; a full queue is an error the status bar
// shows, never a frozen terminal.
type inputForwarder struct {
	*pane.VT // the mirror: the read side

	mi   *mirror
	q    chan inputItem
	done chan struct{}
}

type inputItem struct {
	key   *pane.KeyEvent
	mouse *pane.MouseEvent
	paste []byte
}

const (
	// inputQueueLen is how many events may wait for the daemon. Generous: a
	// held key autorepeats at ~30/s, so this is half a minute of a stalled
	// daemon before anything is refused.
	inputQueueLen = 1024
	// inputSendTimeout bounds one delivery. The daemon bounds its own backend
	// call at ten seconds; this is that plus the round trip.
	inputSendTimeout = 12 * time.Second
)

// errInputBacklog is returned when the daemon is not keeping up with typing.
var errInputBacklog = errors.New("remote: the daemon is not accepting input (queue full); the key was dropped")

func newInputForwarder(mi *mirror) *inputForwarder {
	f := &inputForwarder{
		VT:   mi.vt,
		mi:   mi,
		q:    make(chan inputItem, inputQueueLen),
		done: make(chan struct{}),
	}
	go f.loop()
	return f
}

func (f *inputForwarder) loop() {
	defer close(f.done)
	for {
		select {
		case <-f.mi.stop:
			return
		case it := <-f.q:
			f.send(it)
		}
	}
}

func (f *inputForwarder) send(it inputItem) {
	ctx, cancel := context.WithTimeout(context.Background(), inputSendTimeout)
	defer cancel()
	c := f.mi.m.c
	sid, pid := string(f.mi.sess), string(f.mi.pane)
	var err error
	switch {
	case it.key != nil:
		err = c.SendPaneKey(ctx, sid, pid, *it.key)
	case it.mouse != nil:
		err = c.SendPaneMouse(ctx, sid, pid, *it.mouse)
	default:
		_, err = c.WritePane(ctx, sid, pid, it.paste, true)
	}
	if err != nil {
		// Warn, not Debug: this is the user's typing not arriving.
		f.mi.m.log.Warn("input did not reach the pane", "session", sid, "pane", pid, "err", err)
	}
}

func (f *inputForwarder) enqueue(it inputItem) error {
	select {
	case <-f.mi.stop:
		return pane.ErrClosed
	default:
	}
	select {
	case f.q <- it:
		return nil
	default:
		return errInputBacklog
	}
}

// wait blocks until the delivery goroutine has returned. Call after mi.stop is
// closed.
func (f *inputForwarder) wait() { <-f.done }

// SendKey implements [pane.PaneBackend] by sending the key to the daemon.
func (f *inputForwarder) SendKey(k pane.KeyEvent) error { return f.enqueue(inputItem{key: &k}) }

// SendMouse implements [pane.PaneBackend] by sending the event to the daemon.
func (f *inputForwarder) SendMouse(m pane.MouseEvent) error { return f.enqueue(inputItem{mouse: &m}) }

// Paste implements [pane.PaneBackend]. The text travels whole, in one request,
// and the daemon's backend sanitises and brackets it: this is the ADR-001 gate
// and nothing here may split, wrap or pre-process the payload.
func (f *inputForwarder) Paste(text []byte) error {
	return f.enqueue(inputItem{paste: append([]byte(nil), text...)})
}
