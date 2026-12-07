package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// blockingRunner is a fakeRunner whose Resize can be held open, which is the
// only lever a test has on sess.mu: applyGeometryLocked runs under that lock and
// calls Runner.Resize, so a Resize that blocks pins the lock and therefore stalls
// the pane's publisher goroutine deterministically. That is what makes the
// output-queue overflow in TestResyncMarkerFollowsThePreGapBytes reproducible
// instead of a race against the scheduler.
type blockingRunner struct {
	fakeRunner
	gate    atomic.Pointer[chan struct{}]
	entered chan struct{}
	once    sync.Once
}

func (b *blockingRunner) Resize(cols, rows int) error {
	if g := b.gate.Load(); g != nil {
		b.once.Do(func() { close(b.entered) })
		<-*g
	}
	return b.fakeRunner.Resize(cols, rows)
}

// resizeLog is the sizes a runner's PTY was actually set to, in order.
func (f *fakeRunner) resizeLog() [][2]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]int(nil), f.resizes...)
}

// newBlockingMux is newFakeMux with blockingRunners.
func newBlockingMux(t *testing.T, tune ...func(*Options)) (*Mux, func(int) *blockingRunner) {
	t.Helper()
	var mu sync.Mutex
	var all []*blockingRunner
	o := Options{
		NewBackend: func(cols, rows, _ int) pane.PaneBackend { return pane.NewFake(cols, rows) },
		Start: func(cfg pane.Config) (Runner, error) {
			br := &blockingRunner{
				fakeRunner: fakeRunner{
					backend: cfg.Backend,
					cols:    cfg.Cols,
					rows:    cfg.Rows,
					exited:  make(chan struct{}),
				},
				entered: make(chan struct{}),
			}
			mu.Lock()
			all = append(all, br)
			mu.Unlock()
			return br, nil
		},
		ExitDrain: 20 * time.Millisecond,
	}
	for _, f := range tune {
		f(&o)
	}
	m := NewWithOptions(o)
	t.Cleanup(func() { _ = m.Close() })
	return m, func(i int) *blockingRunner {
		mu.Lock()
		defer mu.Unlock()
		if i >= len(all) {
			return nil
		}
		return all[i]
	}
}

// TestPaneOutlivesEveryWayAClientCanGoAwayInThisLane is the "a pane outlives its
// clients" invariant attacked with every client departure this package can
// express. A socket does not exist at this layer, so the four things a dropped
// connection actually does to a Manager are each tried: the subscription's
// context is cancelled (what the daemon's per-conn context does when a socket
// dies), the cancel func is called (a graceful detach), Detach forgets the
// client's viewport, and finally Close shuts the whole Manager down the way a
// server exit does. None of them may end the program in the pane.
func TestPaneOutlivesEveryWayAClientCanGoAwayInThisLane(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 200, Rows: 60, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID
	fr := fs.at(0)

	// Two clients, each attached at a size and each watching the stream.
	hardCtx, hardDrop := context.WithCancel(ctx)
	hardCh, hardCancel, err := m.Subscribe(hardCtx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer hardCancel()
	softCh, softCancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Resize(ctx, s.ID, "hard", 100, 40); err != nil {
		t.Fatal(err)
	}
	if err := m.Resize(ctx, s.ID, "soft", 80, 24); err != nil {
		t.Fatal(err)
	}

	// 1. The socket dies: the connection's context is cancelled underneath the
	//    subscription. The stream must end and the pane must not.
	hardDrop()
	if !drainUntilClosed(t, hardCh) {
		t.Fatal("a cancelled connection context did not end the subscription")
	}
	if err := m.Detach(ctx, s.ID, "hard"); err != nil {
		t.Fatalf("detach after a hard drop: %v", err)
	}
	if fr.closeCount() != 0 {
		t.Fatal("a dropped connection killed the pane")
	}
	if err := m.Write(ctx, s.ID, p, []byte("alive 1")); err != nil {
		t.Fatalf("pane unusable after a hard drop: %v", err)
	}

	// 2. A graceful detach of the last client.
	softCancel()
	// A cancelled subscription's channel is closed, but the events already
	// buffered in it are still delivered first, so "ended" means drained-then-
	// closed, not closed-on-the-next-read.
	if !drainUntilClosed(t, softCh) {
		t.Fatal("cancel did not end the stream")
	}
	if err := m.Detach(ctx, s.ID, "soft"); err != nil {
		t.Fatal(err)
	}
	if fr.closeCount() != 0 {
		t.Fatal("detaching the last client killed the pane")
	}
	info, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if info.Attached != 0 {
		t.Fatalf("attached = %d after both clients left, want 0", info.Attached)
	}
	if info.Panes[0].Cols != 200 || info.Panes[0].Rows != 60 {
		t.Fatalf("pane = %dx%d, want the base 200x60 back", info.Panes[0].Cols, info.Panes[0].Rows)
	}

	// 3. A brand new client attaches to the pane nobody was watching and gets
	//    its output, which is the whole point of surviving the disconnect.
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatalf("reattach after everyone left: %v", err)
	}
	defer cancel()
	fr.emit([]byte("still-running"))
	var saw bool
	deadline := time.After(3 * time.Second)
	for !saw {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("the reattached stream ended")
			}
			if ev.Kind == EventPaneOutput && string(ev.Data) == "still-running" {
				saw = true
			}
		case <-deadline:
			t.Fatal("a reattached client received no output from the surviving pane")
		}
	}

	// 4. Server shutdown. Close ends subscriptions and refuses work but must not
	//    kill the pane; that is why the daemon has to Kill first.
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if fr.closeCount() != 0 {
		t.Fatal("Close killed the pane")
	}
}

// TestMuxCloseLeavesSurvivingPanesReachableOnlyThroughBackend pins what Close
// actually leaves behind, because mux.go's comment claims the panes "are handed
// over by id" and the session lookup refuses every caller after Close. Backend
// is the one accessor that does not consult m.closed, so it is the only handover
// there is. The next lane needs to know that, rather than discover it.
func TestMuxCloseLeavesSurvivingPanesReachableOnlyThroughBackend(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	// Everything that goes through the session lookup refuses.
	refused := []struct {
		name string
		call func() error
	}{
		{"Get", func() error { _, e := m.Get(ctx, s.ID); return e }},
		{"Write", func() error { return m.Write(ctx, s.ID, p, []byte("x")) }},
		{"Resize", func() error { return m.Resize(ctx, s.ID, "c", 80, 24) }},
		{"NewPane", func() error { _, e := m.NewPane(ctx, s.ID, echoSpec()); return e }},
		{"ClosePane", func() error { return m.ClosePane(ctx, s.ID, p) }},
		{"Snapshot", func() error { _, e := m.Snapshot(ctx, s.ID, p, 0); return e }},
		{"Subscribe", func() error { _, _, e := m.Subscribe(ctx, s.ID); return e }},
		{"List", func() error { _, e := m.List(ctx); return e }},
	}
	for _, c := range refused {
		if err := c.call(); !errors.Is(err, ErrClosed) {
			t.Errorf("%s after Close = %v, want ErrClosed", c.name, err)
		}
	}
	if fs.at(0).closeCount() != 0 {
		t.Fatal("Close killed the pane; the package contract says it must not")
	}

	// Backend does not consult m.closed, so an in-process renderer can still
	// paint a surviving pane.
	if _, ok := m.Backend(s.ID, p); !ok {
		t.Error("Backend after Close = not found; then nothing survives Close at all")
	}

	// And Kill does not either, which is the only thing that makes a
	// Close-before-Kill shutdown recoverable instead of a permanent orphan.
	if err := m.Kill(ctx, s.ID); err != nil {
		t.Fatalf("Kill after Close = %v; the surviving panes would be unreapable", err)
	}
	if fs.at(0).closeCount() == 0 {
		t.Error("Kill after Close did not end the pane")
	}
	if _, ok := m.Backend(s.ID, p); ok {
		t.Error("Backend still answers for a killed pane")
	}
}

// drainUntilClosed reads a subscription to completion, reporting whether it
// ended (closed) rather than merely went quiet.
func drainUntilClosed(t *testing.T, ch <-chan Event) bool {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// TestWedgedSubscriberDoesNotStarveAnotherPaneInTheSameSession is the fan-out
// invariant at the point it is most likely to be wrong. Every subscriber send
// happens under the one sess.mu that every pane's publisher also takes, so a
// subscriber that never reads is in the lock path of panes it has nothing to do
// with. One pane is flooded while a second pane's output must keep arriving.
func TestWedgedSubscriberDoesNotStarveAnotherPaneInTheSameSession(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t, func(o *Options) {
		o.SubscriberBuffer = 2
		o.OutputBuffer = 2
	})
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 160, Rows: 48, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.NewPane(ctx, s.ID, echoSpec())
	if err != nil {
		t.Fatal(err)
	}

	// Never read. On a 2-deep buffer this is wedged almost immediately.
	_, deadCancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer deadCancel()

	live, liveCancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer liveCancel()
	var fromSecond atomic.Int64
	go func() {
		for ev := range live {
			if ev.Kind == EventPaneOutput && ev.Pane == second.ID {
				fromSecond.Add(1)
			}
		}
	}()

	p1, p2 := fs.at(0), fs.at(1)
	stop := make(chan struct{})
	var flooded atomic.Int64
	go func() { // flood pane one for the whole test
		for {
			select {
			case <-stop:
				return
			default:
			}
			p1.emit([]byte("xxxxxxxx"))
			flooded.Add(1)
		}
	}()
	defer close(stop)

	// Pane two must still get through to the healthy subscriber while pane one
	// is saturating a wedged one.
	start := time.Now()
	for fromSecond.Load() < 20 {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("pane two delivered %d events in %v while pane one was flooding a wedged subscriber: the fan-out starves across panes",
				fromSecond.Load(), time.Since(start))
		}
		p2.emit([]byte("two"))
		time.Sleep(time.Millisecond)
	}
	if flooded.Load() < 1000 {
		t.Fatalf("the flooding pane only managed %d writes: it was being throttled", flooded.Load())
	}
	// And pane one is still a live pane, not a casualty.
	if err := m.Write(ctx, s.ID, "s1.p1", []byte("ok")); err != nil {
		t.Fatalf("flooded pane unusable: %v", err)
	}
}

// TestResyncMarkerFollowsThePreGapBytes is a correctness test for the drop
// signal, not a liveness one.
//
// offer() records a drop when ps.out is full, which is strictly AFTER everything
// already queued there. So the marker has to be published after that backlog,
// not before it: a client told "repaint from Snapshot" fetches a grid that
// already contains the backlog, and if the backlog then arrives as output it is
// rendered a second time, which is visible corruption rather than a missed
// repaint. sub.send's own overflow marker is the opposite case and is correctly
// emitted first, because those events were dropped before this point.
func TestResyncMarkerFollowsThePreGapBytes(t *testing.T) {
	t.Parallel()
	m, runners := newBlockingMux(t, func(o *Options) {
		o.OutputBuffer = 2
		o.SubscriberBuffer = 64
	})
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 80, Rows: 24, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	// Pin sess.mu by making the resize that applyGeometryLocked performs block.
	// With the lock held the publisher cannot drain, so the queue overflows.
	br := runners(0)
	gate := make(chan struct{})
	br.gate.Store(&gate)
	resized := make(chan error, 1)
	go func() { resized <- m.Resize(ctx, s.ID, "client", 60, 20) }()
	select {
	case <-br.entered: // sess.mu is now held by the blocked resize
	case err := <-resized:
		t.Fatalf("resize finished without blocking: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the resize never reached the blocking runner")
	}

	// Enough chunks that ps.out (2 deep) overflows and offer records the drop.
	for i := range 64 {
		br.emit([]byte{byte('a' + i%26)})
	}
	close(gate)
	if err := <-resized; err != nil {
		t.Fatal(err)
	}

	var (
		outputs  int
		resyncs  int
		firstBad bool
	)
	deadline := time.After(5 * time.Second)
	for resyncs == 0 {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("stream ended")
			}
			switch ev.Kind {
			case EventPaneOutput:
				outputs++
			case EventResync:
				resyncs++
				if ev.Pane != p {
					t.Fatalf("resync names %q, want %q", ev.Pane, p)
				}
				if outputs == 0 {
					firstBad = true
				}
			}
		case <-deadline:
			t.Fatalf("no resync after a queue overflow (%d outputs seen); the drop was never signalled", outputs)
		}
	}
	if firstBad {
		t.Fatal("the resync marker preceded the pre-gap output: a client repainting from Snapshot then re-renders the backlog")
	}
}

// TestGeometryAndPTYAgreeAcrossZoomAndUnzoom covers the mutation the lane's own
// geometry test leaves out. A zoomed-away pane has no rectangle, so
// applyGeometryLocked skips it; the question is whether it is resized BACK on
// unzoom, and whether every visible pane's PTY matches Rects at every step.
func TestGeometryAndPTYAgreeAcrossZoomAndUnzoom(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 120, Rows: 40, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	a := s.Panes[0].ID
	bi, err := m.NewPane(ctx, s.ID, echoSpec())
	if err != nil {
		t.Fatal(err)
	}
	b := bi.ID
	runnerOf := map[PaneID]*fakeRunner{a: fs.at(0), b: fs.at(1)}

	agree := func(when string) {
		t.Helper()
		rects, err := m.Rects(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rects) == 0 {
			t.Fatalf("%s: no rectangles at all", when)
		}
		for id, r := range rects {
			c, rw := runnerOf[id].size()
			if c != max(1, r.Width) || rw != max(1, r.Height) {
				t.Fatalf("%s: pane %s PTY is %dx%d but its rectangle is %dx%d",
					when, id, c, rw, r.Width, r.Height)
			}
		}
	}
	agree("after the split")

	sizeBefore := func(id PaneID) (int, int) { return runnerOf[id].size() }
	bc, br := sizeBefore(b)

	if err := m.Zoom(ctx, s.ID, a, true); err != nil {
		t.Fatal(err)
	}
	rects, err := m.Rects(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rects[b]; ok {
		t.Fatal("the hidden pane still has a rectangle while zoomed")
	}
	if c, r := runnerOf[a].size(); c != 120 || r != 40 {
		t.Fatalf("zoomed pane PTY = %dx%d, want the whole 120x40", c, r)
	}
	agree("while zoomed")

	if err := m.Zoom(ctx, s.ID, a, false); err != nil {
		t.Fatal(err)
	}
	agree("after unzoom")
	if c, r := runnerOf[b].size(); c != bc || r != br {
		t.Fatalf("unzoom left the hidden pane at %dx%d, want its pre-zoom %dx%d", c, r, bc, br)
	}

	// Closing one pane must hand the whole viewport to the survivor.
	if err := m.ClosePane(ctx, s.ID, b); err != nil {
		t.Fatal(err)
	}
	agree("after closing the sibling")
	if c, r := runnerOf[a].size(); c != 120 || r != 40 {
		t.Fatalf("survivor PTY = %dx%d, want the whole 120x40", c, r)
	}
}

// TestExitedPaneReportsTheSizeItsGridIsActuallyAt is the other half of the
// geometry invariant. applyGeometryLocked deliberately does not resize a pane
// whose program has exited, because there is nothing to resize; so PaneInfo must
// not report the new rectangle's size either, or a remote client lays the dead
// pane's snapshot out at a size the snapshot is not.
func TestExitedPaneReportsTheSizeItsGridIsActuallyAt(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 120, Rows: 40, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	dead := s.Panes[0].ID
	fr := fs.at(0)

	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	fr.exit(errors.New("exit status 7"))
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("stream ended before the exit event")
			}
			if ev.Kind == EventPaneExit {
				goto exited
			}
		case <-deadline:
			t.Fatal("no exit event")
		}
	}
exited:
	before, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	gridCols, gridRows := before.Panes[0].Cols, before.Panes[0].Rows
	resizesBefore := len(fr.resizeLog())

	// Split beside the corpse: its rectangle halves, its grid cannot.
	if _, err := m.NewPane(ctx, s.ID, echoSpec()); err != nil {
		t.Fatal(err)
	}
	after, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got PaneInfo
	for _, pi := range after.Panes {
		if pi.ID == dead {
			got = pi
		}
	}
	if got.ID == "" {
		t.Fatal("the exited pane vanished from Info")
	}
	if len(fr.resizeLog()) != resizesBefore {
		t.Fatalf("an exited pane was resized: %v", fr.resizeLog())
	}
	if got.Cols != gridCols || got.Rows != gridRows {
		t.Fatalf("exited pane reports %dx%d but its grid is still %dx%d, and nothing resized it",
			got.Cols, got.Rows, gridCols, gridRows)
	}
}

// TestGapIsAnnouncedEvenUnderContinuousOutput is the other half of the ordering
// fix. Deferring the marker until the pre-gap backlog has drained must not mean
// deferring it until the pane goes quiet: a flooded pane's queue may never be
// observed empty, and a client that is never told to repaint keeps rendering
// across a hole forever. The marker is therefore due after at most cap(out)
// further chunks.
func TestGapIsAnnouncedEvenUnderContinuousOutput(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t, func(o *Options) {
		o.OutputBuffer = 4
		o.SubscriberBuffer = 4096 // the subscriber is NOT the bottleneck here
	})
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

	fr := fs.at(0)
	stop := make(chan struct{})
	go func() { // never stops producing until the test says so
		for {
			select {
			case <-stop:
				return
			default:
			}
			fr.emit([]byte("yyyyyyyyyyyyyyyy"))
		}
	}()
	defer close(stop)

	var outputs int
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("stream ended")
			}
			switch ev.Kind {
			case EventPaneOutput:
				outputs++
			case EventResync:
				if outputs == 0 {
					t.Fatal("the marker still precedes the pre-gap output")
				}
				return // announced while output was still flowing: the point
			}
		case <-deadline:
			t.Fatalf("a dropped chunk was never signalled under continuous output (%d outputs seen)", outputs)
		}
	}
}
