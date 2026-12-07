package daemon

// Integration tests: the REAL session.Mux behind the real handler set, over a
// real socket.
//
// handlers_test.go runs against a fake Manager on purpose — the daemon may only
// know the interface — but a fake that was written alongside the handlers
// agrees with them by construction. These tests are the ones that can disagree:
// they wire daemon.NewServer to session.NewWithOptions and assert the two
// invariants the phase lives or dies on against the implementation that will
// actually ship.
//
// No process is ever started: Options.Start returns a runner that owns no PTY
// and no child, and Options.NewBackend returns a pane.Fake. Every socket lives
// in t.TempDir(). Nothing here reads or writes the user's own configuration and
// nothing here goes near a live control endpoint.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/session"
)

// testRunner is a pane that owns no PTY and no process. It records the calls
// that would end a real one, which is how these tests prove a pane outlived
// its clients: closes must stay at zero.
type testRunner struct {
	mu      sync.Mutex
	backend pane.PaneBackend // the Mux's output tee
	exited  chan struct{}
	closes  atomic.Int64
	written []byte
	cols    atomic.Int64
	rows    atomic.Int64
}

func (r *testRunner) Backend() pane.PaneBackend { return r.backend }

func (r *testRunner) Resize(cols, rows int) error {
	r.cols.Store(int64(cols))
	r.rows.Store(int64(rows))
	return nil
}

func (r *testRunner) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.written = append(r.written, b...)
	return len(b), nil
}

func (r *testRunner) wrote() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.written)
}

// Close is what must NEVER be called by a detach, a dropped socket or a server
// shutdown.
func (r *testRunner) Close() error {
	r.closes.Add(1)
	close(r.exited)
	return nil
}

func (r *testRunner) Exited() <-chan struct{} { return r.exited }
func (r *testRunner) ExitErr() error          { return nil }
func (r *testRunner) ExitCode() int           { return -1 }
func (r *testRunner) Pid() int                { return 4242 }

// emit pushes output the way a PTY would: into the Config.Backend the Mux
// handed us, which is the tee that feeds both the emulator and the fan-out.
func (r *testRunner) emit(s string) {
	_, _ = r.backend.Write([]byte(s))
}

type realFixture struct {
	mux     *session.Mux
	srv     *Server
	ep      Endpoint
	runners func() []*testRunner
}

func newRealManagerServer(t *testing.T, subBuffer, outBuffer, eventQueue int) *realFixture {
	t.Helper()
	var mu sync.Mutex
	var runners []*testRunner
	mux := session.NewWithOptions(session.Options{
		NewBackend: func(cols, rows, scrollback int) pane.PaneBackend {
			return pane.NewFake(cols, rows)
		},
		Start: func(cfg pane.Config) (session.Runner, error) {
			r := &testRunner{backend: cfg.Backend, exited: make(chan struct{})}
			_ = r.Resize(cfg.Cols, cfg.Rows)
			mu.Lock()
			runners = append(runners, r)
			mu.Unlock()
			return r, nil
		},
		SubscriberBuffer: subBuffer,
		OutputBuffer:     outBuffer,
	})
	t.Cleanup(func() { _ = mux.Close() })
	srv, ep := newManagerServer(t, mux, eventQueue)
	return &realFixture{
		mux: mux, srv: srv, ep: ep,
		runners: func() []*testRunner {
			mu.Lock()
			defer mu.Unlock()
			return append([]*testRunner(nil), runners...)
		},
	}
}

func (f *realFixture) totalCloses() int64 {
	var n int64
	for _, r := range f.runners() {
		n += r.closes.Load()
	}
	return n
}

// paneSize reads one pane's PTY size straight from the Manager, which is the
// only source of truth for the smallest-attached-viewport rule.
func (f *realFixture) paneSize(t *testing.T, sid string) (int, int) {
	t.Helper()
	info, err := f.mux.Get(context.Background(), session.ID(sid))
	if err != nil {
		t.Fatalf("Get(%q): %v", sid, err)
	}
	if len(info.Panes) == 0 {
		t.Fatalf("session %q has no panes", sid)
	}
	return info.Panes[0].Cols, info.Panes[0].Rows
}

// ---------------------------------------------------------------------------
// A pane outlives its clients — against the real Manager
// ---------------------------------------------------------------------------

func TestRealManagerPaneSurvivesAHardDisconnect(t *testing.T) {
	f := newRealManagerServer(t, 0, 0, 0)
	ctx := context.Background()

	first := dialTest(t, f.ep)
	si, err := first.CreateSession(ctx, SessionCreateRequest{
		Name: "survivor", Command: []string{"claude"}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := si.Panes[0].ID
	if _, err := first.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	runners := f.runners()
	if len(runners) != 1 {
		t.Fatalf("expected one pane, got %d", len(runners))
	}
	// Output through the real path, so the fan-out is exercised...
	runners[0].emit("hello from the agent")
	nextEvent(t, first, EventPaneOutput, 5*time.Second)
	// ...and something recognisable in the grid itself. pane.Fake is not an
	// emulator, so the cells are set directly on the backend the Manager hands
	// out; a real VT would have parsed them out of the write above.
	backend, ok := f.mux.Backend(session.ID(si.ID), session.PaneID(pid))
	if !ok {
		t.Fatal("the Manager has no backend for the new pane")
	}
	backend.(*pane.Fake).SetCell(0, 0, pane.Cell{Content: "O", Width: 1})
	backend.(*pane.Fake).SetCell(1, 0, pane.Cell{Content: "K", Width: 1})

	before, err := first.FetchSnapshot(ctx, SnapshotFetchRequest{SessionID: si.ID, PaneID: pid})
	if err != nil {
		t.Fatal(err)
	}

	// Rip the socket away: no detach, no shutdown. A closed lid, a SIGKILLed
	// client.
	_ = first.Close()
	waitFor(t, "the Manager to see the subscription go", func() bool {
		info, err := f.mux.Get(ctx, session.ID(si.ID))
		return err == nil && info.Attached == 0
	})

	if n := f.totalCloses(); n != 0 {
		t.Fatalf("a dropped socket ended %d pane(s); a pane must outlive its clients", n)
	}
	select {
	case <-runners[0].Exited():
		t.Fatal("the pane exited when its client dropped")
	default:
	}

	// Reconnect: session, pane and grid are all still there.
	second := dialTest(t, f.ep)
	list, err := second.ListSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != si.ID || len(list[0].Panes) != 1 || list[0].Panes[0].Exited {
		t.Fatalf("after reconnect the sessions are %+v", list)
	}
	after, err := second.FetchSnapshot(ctx, SnapshotFetchRequest{SessionID: si.ID, PaneID: pid})
	if err != nil {
		t.Fatal(err)
	}
	gotBefore, err := pane.DecodeSnapshot(before.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	gotAfter, err := pane.DecodeSnapshot(after.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	rowBefore := gotBefore.Grid[0].Cells(gotBefore.Cols)
	rowAfter := gotAfter.Grid[0].Cells(gotAfter.Cols)
	if rowAfter[0].Content != "O" || rowAfter[1].Content != "K" || rowBefore[0] != rowAfter[0] {
		t.Fatalf("the grid did not survive the disconnect: %+v vs %+v", rowBefore[:1], rowAfter[:1])
	}
	// And it is still writable from the new client.
	if _, err := second.WritePane(ctx, si.ID, pid, []byte("still here\r"), false); err != nil {
		t.Fatalf("write after reconnect: %v", err)
	}
	waitFor(t, "the write to reach the pane", func() bool {
		return runners[0].wrote() == "still here\r"
	})
}

func TestRealManagerShutdownAndDetachDoNotKillPanes(t *testing.T) {
	f := newRealManagerServer(t, 0, 0, 0)
	ctx := context.Background()
	c := dialTest(t, f.ep)
	si, err := c.CreateSession(ctx, SessionCreateRequest{Name: "s", Command: []string{"claude"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	ar, err := c.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Detach(ctx, ar.AttachID); err != nil {
		t.Fatal(err)
	}
	if n := f.totalCloses(); n != 0 {
		t.Fatalf("detach ended %d pane(s)", n)
	}

	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := f.srv.Shutdown(sctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if n := f.totalCloses(); n != 0 {
		t.Fatalf("server shutdown ended %d pane(s); the daemon does not own panes", n)
	}
	// The Manager still has the session, and the pane is still alive: a new
	// daemon could pick it straight back up.
	info, err := f.mux.Get(context.Background(), session.ID(si.ID))
	if err != nil {
		t.Fatalf("the session died with the daemon: %v", err)
	}
	if len(info.Panes) != 1 || info.Panes[0].Exited {
		t.Fatalf("after shutdown the panes are %+v", info.Panes)
	}
}

// ---------------------------------------------------------------------------
// The smallest-attached-viewport rule, end to end
// ---------------------------------------------------------------------------

func TestRealManagerViewportShrinksAndGrowsBackOnDetach(t *testing.T) {
	f := newRealManagerServer(t, 0, 0, 0)
	ctx := context.Background()

	big := dialTest(t, f.ep)
	si, err := big.CreateSession(ctx, SessionCreateRequest{Name: "vp", Command: []string{"claude"}, Cols: 100, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := big.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 100, Rows: 40}); err != nil {
		t.Fatal(err)
	}
	if cols, rows := f.paneSize(t, si.ID); cols != 100 || rows != 40 {
		t.Fatalf("one client at 100x40 gave the pane %dx%d", cols, rows)
	}

	small := dialTest(t, f.ep)
	smallAttach, err := small.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 60, Rows: 20})
	if err != nil {
		t.Fatal(err)
	}
	if cols, rows := f.paneSize(t, si.ID); cols != 60 || rows != 20 {
		t.Fatalf("two clients, smallest 60x20, gave the pane %dx%d", cols, rows)
	}

	// A graceful detach must give the viewport back.
	if err := small.Detach(ctx, smallAttach.AttachID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the session to grow back after a detach", func() bool {
		info, err := f.mux.Get(ctx, session.ID(si.ID))
		return err == nil && len(info.Panes) == 1 && info.Panes[0].Cols == 100 && info.Panes[0].Rows == 40
	})

	// And so must a hard disconnect.
	gone := dialTest(t, f.ep)
	if _, err := gone.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 40, Rows: 10}); err != nil {
		t.Fatal(err)
	}
	if cols, _ := f.paneSize(t, si.ID); cols != 40 {
		t.Fatalf("the third client did not clamp the session: cols=%d", cols)
	}
	_ = gone.Close()
	waitFor(t, "the session to grow back after a hard disconnect", func() bool {
		info, err := f.mux.Get(ctx, session.ID(si.ID))
		return err == nil && len(info.Panes) == 1 && info.Panes[0].Cols == 100
	})
	if n := f.totalCloses(); n != 0 {
		t.Fatalf("releasing a viewport ended %d pane(s)", n)
	}
}

// TestRealManagerAViewportSetByPaneResizeIsAlsoGivenBack is the regression test
// for a viewport that only pane.resize ever registered.
//
// A client may attach with no size at all (AttachRequest documents zero as "do
// not constrain") and then send pane.resize — a terminal that learns its size
// from SIGWINCH after attaching does exactly that. That size clamps the session
// under the smallest-attached-viewport rule just as much as an attach-time one,
// so it must be released when the client leaves. Tracking the registration on
// the attachment alone missed this path, and the session stayed clamped to the
// size of a client that was no longer there.
func TestRealManagerAViewportSetByPaneResizeIsAlsoGivenBack(t *testing.T) {
	f := newRealManagerServer(t, 0, 0, 0)
	ctx := context.Background()

	owner := dialTest(t, f.ep)
	si, err := owner.CreateSession(ctx, SessionCreateRequest{Name: "winch", Command: []string{"claude"}, Cols: 120, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 120, Rows: 40}); err != nil {
		t.Fatal(err)
	}

	// Case 1: attach with NO size, then resize, then detach gracefully.
	late := dialTest(t, f.ep)
	lateAttach, err := late.Attach(ctx, AttachRequest{SessionID: si.ID})
	if err != nil {
		t.Fatal(err)
	}
	if cols, _ := f.paneSize(t, si.ID); cols != 120 {
		t.Fatalf("an attach with no size constrained the session: cols=%d", cols)
	}
	if _, _, err := late.ResizePane(ctx, si.ID, si.Panes[0].ID, 50, 15); err != nil {
		t.Fatal(err)
	}
	if cols, rows := f.paneSize(t, si.ID); cols != 50 || rows != 15 {
		t.Fatalf("pane.resize did not clamp the session: %dx%d", cols, rows)
	}
	if err := late.Detach(ctx, lateAttach.AttachID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the session to grow back after a resize-then-detach", func() bool {
		info, err := f.mux.Get(ctx, session.ID(si.ID))
		return err == nil && len(info.Panes) == 1 && info.Panes[0].Cols == 120 && info.Panes[0].Rows == 40
	})

	// Case 2: the same thing, ended by a hard disconnect instead.
	rude := dialTest(t, f.ep)
	if _, err := rude.Attach(ctx, AttachRequest{SessionID: si.ID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rude.ResizePane(ctx, si.ID, si.Panes[0].ID, 44, 11); err != nil {
		t.Fatal(err)
	}
	if cols, _ := f.paneSize(t, si.ID); cols != 44 {
		t.Fatalf("pane.resize did not clamp the session: cols=%d", cols)
	}
	_ = rude.Close()
	waitFor(t, "the session to grow back after a resize-then-disconnect", func() bool {
		info, err := f.mux.Get(ctx, session.ID(si.ID))
		return err == nil && len(info.Panes) == 1 && info.Panes[0].Cols == 120
	})

	// Case 3: a client that never attached at all, only resized. Nothing
	// detaches it, so the connection closing is the only release there is.
	never := dialTest(t, f.ep)
	if _, _, err := never.ResizePane(ctx, si.ID, si.Panes[0].ID, 30, 8); err != nil {
		t.Fatal(err)
	}
	if cols, _ := f.paneSize(t, si.ID); cols != 30 {
		t.Fatalf("a resize without an attach did not clamp the session: cols=%d", cols)
	}
	_ = never.Close()
	waitFor(t, "the session to grow back after an unattached client left", func() bool {
		info, err := f.mux.Get(ctx, session.ID(si.ID))
		return err == nil && len(info.Panes) == 1 && info.Panes[0].Cols == 120
	})
	if n := f.totalCloses(); n != 0 {
		t.Fatalf("releasing a viewport ended %d pane(s)", n)
	}
}

// ---------------------------------------------------------------------------
// The Manager's own drop marker must reach the client
// ---------------------------------------------------------------------------

func TestTranslateForwardsTheManagersResyncMarker(t *testing.T) {
	t.Parallel()
	// session.EventResync is how the Manager says "I dropped this pane's
	// output before you ever saw it". A daemon that does not know the kind
	// drops it as unknown, and the client paints a hole forever.
	a := &attachment{id: "a1", session: "s1", h: &managerHandlers{log: quietLogger()}}
	f, last := a.translate(session.Event{Kind: session.EventResync, Session: "s1", Pane: "p7"})
	if f == nil {
		t.Fatal("the Manager's resync marker was dropped by the daemon")
	}
	if last {
		t.Fatal("a resync marker is not the end of a subscription")
	}
	if f.Event != EventResync {
		t.Fatalf("resync translated to event %q", f.Event)
	}
	var re ResyncEvent
	if err := UnmarshalPayload(f.Payload, &re); err != nil {
		t.Fatal(err)
	}
	if re.SessionID != "s1" || re.PaneID != "p7" || re.AttachID != "a1" {
		t.Fatalf("resync payload = %+v; a client cannot tell which pane to repaint", re)
	}
}

func TestRealManagerResyncMarkerReachesASlowClient(t *testing.T) {
	// A one-deep subscriber queue in the MANAGER, and a roomy one in the
	// daemon: so every drop happens on the Manager's side of the link and the
	// resync the client receives is the Manager's, not the daemon's.
	f := newRealManagerServer(t, 1, 1, 4096)
	ctx := context.Background()

	c := dialTest(t, f.ep)
	si, err := c.CreateSession(ctx, SessionCreateRequest{Name: "flood", Command: []string{"claude"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	pid := si.Panes[0].ID
	if _, err := c.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	runners := f.runners()
	if len(runners) != 1 {
		t.Fatalf("expected one pane, got %d", len(runners))
	}

	// Flood the pane's output path. The Mux drops rather than stall the PTY,
	// and the pane must keep running throughout.
	start := time.Now()
	for i := 0; i < 2000; i++ {
		runners[0].emit("xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("2000 writes into the pane took %s; something applied backpressure to the PTY", elapsed)
	}

	deadline := time.After(20 * time.Second)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				t.Fatal("the event stream closed before any resync arrived")
			}
			if ev.Kind != EventResync {
				continue
			}
			var re ResyncEvent
			if err := UnmarshalPayload(ev.Payload, &re); err != nil {
				t.Fatal(err)
			}
			if re.PaneID != pid {
				// A daemon-side drop (no pane, a count) is a different
				// message; keep looking for the Manager's.
				continue
			}
			if n := f.totalCloses(); n != 0 {
				t.Fatalf("flooding a slow client ended %d pane(s)", n)
			}
			return
		case <-deadline:
			t.Fatal("the Manager dropped this pane's output and the client was never told; it would paint a hole forever")
		}
	}
}

// TestRealManagerOneWedgedClientStarvesNobody is the no-backpressure rule
// against the real Manager: a client that never reads its socket again must
// cost itself its events and nothing else.
func TestRealManagerOneWedgedClientStarvesNobody(t *testing.T) {
	f := newRealManagerServer(t, 0, 0, 4)
	ctx := context.Background()

	owner := dialTest(t, f.ep)
	si, err := owner.CreateSession(ctx, SessionCreateRequest{Name: "wedge", Command: []string{"claude"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	pid := si.Panes[0].ID

	// The wedged client: attaches over a raw connection, then reads nothing.
	wedged := dialRaw(t, f.ep)
	wedged.call(VerbAttach, &AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24})
	resp := wedged.awaitResponse()
	var ar AttachResponse
	if err := UnmarshalPayload(resp.Payload, &ar); err != nil {
		t.Fatal(err)
	}

	healthy := dialTest(t, f.ep)
	if _, err := healthy.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both clients to be attached", func() bool {
		info, err := f.mux.Get(ctx, session.ID(si.ID))
		return err == nil && info.Attached >= 2
	})

	runners := f.runners()
	blob := make([]byte, 32<<10)
	for i := range blob {
		blob[i] = 'a' + byte(i%26)
	}
	start := time.Now()
	for i := 0; i < 200; i++ {
		_, _ = runners[0].backend.Write(blob)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("200 PTY writes took %s with one wedged client; the pane's pump was stalled", elapsed)
	}

	// The pane is alive, the healthy client still gets output and can still
	// make requests, and the wedged client is still just a dropped stream.
	if n := f.totalCloses(); n != 0 {
		t.Fatalf("a wedged client ended %d pane(s)", n)
	}
	nextEvent(t, healthy, EventPaneOutput, 10*time.Second)
	if _, err := healthy.Ping(ctx); err != nil {
		t.Fatalf("the healthy client's requests stopped working: %v", err)
	}
	if _, err := healthy.WritePane(ctx, si.ID, pid, []byte("k"), false); err != nil {
		t.Fatalf("the pane stopped accepting input while a client was wedged: %v", err)
	}
	if att := peekAttachment(f.srv, ar.AttachID); att != nil {
		waitFor(t, "the daemon to drop events for the wedged client", func() bool {
			return att.totalDrops.Load() > 0 || att.pendingDrops.Load() > 0
		})
	}
}

// TestRealManagerTheLastEventOfASubscriptionIsNotRacedAway is the regression
// test for the writer losing whatever was still queued.
//
// pane.exit and session.closed are the two events a client most needs, and
// they are the LAST ones a subscription produces: the reader enqueues the
// frame and then ends the attachment, which closes done. A writer that simply
// returns on done leaves that frame in the queue — and in a select with both
// cases ready Go picks at random, so the client loses the news roughly half
// the time and sits waiting on a session that is already gone.
func TestRealManagerTheLastEventOfASubscriptionIsNotRacedAway(t *testing.T) {
	f := newRealManagerServer(t, 0, 0, 0)
	ctx := context.Background()
	c := dialTest(t, f.ep)

	const rounds = 30
	for i := 0; i < rounds; i++ {
		si, err := c.CreateSession(ctx, SessionCreateRequest{Name: "bye", Command: []string{"claude"}, Cols: 80, Rows: 24})
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if _, err := c.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24}); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		// Put the writer behind first: with frames still queued, the moment
		// done closes the writer has a choice between "leave" and "write the
		// next frame", and the queued session.closed is what it must not
		// throw away.
		for _, r := range f.runners() {
			for j := 0; j < 40; j++ {
				r.emit("0123456789abcdefghijklmnopqrstuvwxyz0123456789")
			}
		}
		// Kill is one of the only two things allowed to end a pane, and it
		// closes the subscription — which is exactly the moment under test.
		if err := f.mux.Kill(ctx, session.ID(si.ID)); err != nil {
			t.Fatalf("round %d kill: %v", i, err)
		}
		deadline := time.After(5 * time.Second)
		got := false
		for !got {
			select {
			case ev, ok := <-c.Events():
				if !ok {
					t.Fatalf("round %d: the event stream closed", i)
				}
				if ev.Kind == EventSessionClosed {
					var sc SessionClosedEvent
					if err := UnmarshalPayload(ev.Payload, &sc); err != nil {
						t.Fatal(err)
					}
					if sc.SessionID != si.ID {
						t.Fatalf("round %d: session.closed named %q, wanted %q", i, sc.SessionID, si.ID)
					}
					got = true
				}
			case <-deadline:
				t.Fatalf("round %d: the client was never told its session closed", i)
			}
		}
	}
}
