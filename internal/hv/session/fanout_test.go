package session

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestSlowSubscriberNeverBlocksThePaneOrOtherSubscribers is the test this
// package exists for. A subscriber that never reads must not stall the pane's
// output pump, and must not cost the other subscribers a single byte.
func TestSlowSubscriberNeverBlocksThePaneOrOtherSubscribers(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t, func(o *Options) {
		o.SubscriberBuffer = 4
		o.OutputBuffer = 4
	})
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 80, Rows: 24, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID

	dead, deadCancel, err := m.Subscribe(ctx, s.ID) // never read during the flood
	if err != nil {
		t.Fatal(err)
	}
	defer deadCancel()
	live, liveCancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer liveCancel()

	// The live subscriber drains continuously, as a healthy client does.
	var liveOutputs, liveResyncs atomic.Int64
	sawLast := make(chan struct{})
	go func() {
		for ev := range live {
			switch ev.Kind {
			case EventPaneOutput:
				liveOutputs.Add(1)
				if string(ev.Data) == "LAST" {
					select {
					case sawLast <- struct{}{}:
					default:
					}
				}
			case EventResync:
				liveResyncs.Add(1)
			}
		}
	}()

	fr := fs.at(0)
	const chunks = 5000
	start := time.Now()
	for i := range chunks {
		fr.emit([]byte{byte('a' + i%26)})
	}
	elapsed := time.Since(start)
	// No backpressure means the PTY side returned at memory speed even though
	// one subscriber never read a byte.
	if elapsed > 5*time.Second {
		t.Fatalf("%d emits took %v: the pane was being throttled by a subscriber", chunks, elapsed)
	}

	// The pane is still running and the live subscriber still receives. The
	// sentinel is re-emitted because the flood legitimately overflowed the
	// pane's own publish queue too: dropping there is the same bargain, and
	// what is being proved here is liveness, not that no byte was ever dropped.
	done := false
	for deadline := time.Now().Add(5 * time.Second); !done && time.Now().Before(deadline); {
		fr.emit([]byte("LAST"))
		select {
		case <-sawLast:
			done = true
		case <-time.After(5 * time.Millisecond):
		}
	}
	if !done {
		t.Fatal("the healthy subscriber stopped receiving because another one wedged")
	}
	if liveOutputs.Load() == 0 {
		t.Fatal("the healthy subscriber received nothing")
	}

	// The wedged subscriber was dropped, not blocked, and the drop is signalled:
	// drain it, then one more event must be preceded by a resync marker telling
	// it to repaint from Snapshot.
	got := drain(dead)
	if len(got) > 4 {
		t.Fatalf("the wedged subscriber queued %d events on a 4-deep buffer", len(got))
	}
	fr.emit([]byte("after-the-gap"))
	var sawResync bool
	deadline := time.After(3 * time.Second)
	for !sawResync {
		select {
		case ev := <-dead:
			if ev.Kind == EventResync {
				sawResync = true
				if ev.Pane != p {
					t.Fatalf("resync names pane %q, want %q", ev.Pane, p)
				}
			}
		case <-deadline:
			t.Fatal("no EventResync after dropping events for a wedged subscriber")
		}
	}

	// And the pane is still usable.
	if err := m.Write(ctx, s.ID, p, []byte("x")); err != nil {
		t.Fatalf("pane unusable after the flood: %v", err)
	}
}

// TestOutputDataIsNotAliased proves the fan-out cannot hand two subscribers a
// buffer that the PTY reader is about to overwrite. *pane.Pane pumps the PTY
// with io.Copy, which reuses one buffer for the pane's whole life.
func TestOutputDataIsNotAliased(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	reused := []byte("first")
	fs.at(0).emit(reused)
	copy(reused, "XXXXX") // the pump's next read, overwriting the same buffer

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Kind != EventPaneOutput {
				continue
			}
			if string(ev.Data) != "first" {
				t.Fatalf("event data = %q: the fan-out aliased the pump's buffer", ev.Data)
			}
			return
		case <-deadline:
			t.Fatal("no output event")
		}
	}
}

func TestSubscribeCancelIsIdempotentAndEndsTheStream(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	cancel()
	// The stream ends...
	for ev := range ch {
		_ = ev
	}
	// ...and the pane keeps running: detaching a client never kills a pane.
	fs.at(0).emit([]byte("still alive"))
	if fs.at(0).closeCount() != 0 {
		t.Fatal("cancelling a subscription closed the pane")
	}
}

func TestSubscriptionEndsWhenItsContextIsCancelled(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	s, err := m.Create(context.Background(), CreateSpec{First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	stop()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("cancelling the context did not end the subscription")
		}
	}
}

func TestLayoutEventsAccompanyMutations(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 80, Rows: 24, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	if _, err := m.NewPane(ctx, s.ID, echoSpec()); err != nil {
		t.Fatal(err)
	}
	if err := m.Resize(ctx, s.ID, "c1", 50, 20); err != nil {
		t.Fatal(err)
	}
	// A resize that changes nothing publishes nothing.
	if err := m.Resize(ctx, s.ID, "c1", 50, 20); err != nil {
		t.Fatal(err)
	}
	evs := drain(ch)
	layouts := 0
	for _, ev := range evs {
		if ev.Kind == EventLayout {
			layouts++
		}
	}
	if layouts != 2 {
		t.Fatalf("layout events = %d, want 2 (split, resize): %+v", layouts, evs)
	}
}
