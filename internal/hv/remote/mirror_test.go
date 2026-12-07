package remote

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/session"
)

// grid is the mirror's screen as text, which is the only thing a user actually
// sees and therefore the only thing worth asserting on.
func grid(t *testing.T, m *Manager) string {
	t.Helper()
	b, ok := m.Backend(testSession, testPane)
	if !ok {
		t.Fatal("no mirror")
	}
	r, ok := b.(interface{ Render() string })
	if !ok {
		t.Fatal("the mirror is not a renderable VT")
	}
	return r.Render()
}

func normalise(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		out = append(out, strings.TrimRight(line, " "))
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

// ---------------------------------------------------------------------------
// 1. A gap is a repaint, never a hole
// ---------------------------------------------------------------------------

// TestASeqGapRepaintsFromTheAuthoritativeSnapshot is the rule the package doc
// calls rule 1. The daemon's grid gets three writes; the client is only told
// about the first and the third, with a Seq that skips. A mirror that painted
// the stream regardless would show the first and third and be missing the
// second forever — a grid that never existed on the daemon's side.
func TestASeqGapRepaintsFromTheAuthoritativeSnapshot(t *testing.T) {
	fx := newFixture(t, 40, 6)
	mi := fx.mirror(t)

	fx.st.write("one\r\n")
	fx.f.output(testSession, testPane, 1, "one\r\n")
	eventually(t, "the first chunk to be mirrored", 2*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "one")
	})

	// The daemon writes two more chunks; the client is told about the second
	// only, with a Seq that leaves a hole where the lost one was.
	fx.st.write("two\r\n")
	fx.st.write("three\r\n")
	fx.f.output(testSession, testPane, 3, "three\r\n")

	eventually(t, "the mirror to match the authoritative grid", 3*time.Second, func() bool {
		return normalise(grid(t, fx.m)) == normalise(fx.st.render())
	})
	got := normalise(grid(t, fx.m))
	if !strings.Contains(got, "two") {
		t.Fatalf("the mirror is missing the chunk it never received; it painted the hole instead of repainting:\n%s", got)
	}
	// And exactly once each: a resync that replayed the stream on top of the
	// snapshot would print "three" twice.
	for _, want := range []string{"one", "two", "three"} {
		if n := strings.Count(got, want); n != 1 {
			t.Errorf("%q appears %d times in the mirror, want exactly 1:\n%s", want, n, got)
		}
	}
	_ = mi
}

// TestAResyncEventRepaintsEvenWithNoSeqGap covers the other trigger: the daemon
// dropped output before it ever reached the wire, so the Seq numbers the client
// sees are perfectly contiguous and the bytes are not. Trusting Seq alone here
// is how a client paints a hole with a clean conscience.
func TestAResyncEventRepaintsEvenWithNoSeqGap(t *testing.T) {
	fx := newFixture(t, 40, 6)
	fx.mirror(t)

	fx.st.write("before\r\n")
	fx.f.output(testSession, testPane, 1, "before\r\n")
	eventually(t, "the first chunk", 2*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "before")
	})

	// The daemon's grid moves on, and the client is told only that it lost
	// output — no bytes, no gap in Seq.
	fx.st.write("lost-to-the-drop\r\n")
	fx.f.push(daemon.EventResync, &daemon.ResyncEvent{
		SessionID: testSession, PaneID: testPane, Dropped: 1, Reason: "test",
	})

	eventually(t, "the mirror to match the authoritative grid", 3*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "lost-to-the-drop")
	})
	if got, want := normalise(grid(t, fx.m)), normalise(fx.st.render()); got != want {
		t.Fatalf("mirror after resync:\n%s\nwant:\n%s", got, want)
	}
}

// TestASubscriberIsToldAboutAGap proves the client passes the signal on. A
// renderer that is never told has no reason to re-read the mirror, so the
// repaint is invisible until the next byte arrives.
func TestASubscriberIsToldAboutAGap(t *testing.T) {
	fx := newFixture(t, 40, 6)
	fx.mirror(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, stop, err := fx.m.Subscribe(ctx, testSession)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer stop()

	fx.f.output(testSession, testPane, 1, "a")
	fx.f.output(testSession, testPane, 9, "b")

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("the subscription ended without a resync")
			}
			if ev.Kind == session.EventResync {
				if ev.Pane != testPane {
					t.Errorf("resync names pane %q, want %q", ev.Pane, testPane)
				}
				return
			}
		case <-deadline:
			t.Fatal("no resync reached the subscriber")
		}
	}
}

// ---------------------------------------------------------------------------
// 2. The ordering discipline around a snapshot fetch
// ---------------------------------------------------------------------------

// TestBytesArrivingDuringAFetchAreNotLost is the first half of hazard 2. The
// snapshot response is held back while the pane keeps printing, so the fetch
// completes with bytes already overtaken. A mirror that restored and shrugged
// would be permanently behind.
func TestBytesArrivingDuringAFetchAreNotLost(t *testing.T) {
	fx := newFixture(t, 40, 8)
	fx.mirror(t)

	release := make(chan struct{})
	var once sync.Once
	fx.f.handle(daemon.VerbSnapshotFetch, func(json.RawMessage) (any, *daemon.Error) {
		// Hold the FIRST fetch only: the resync must be able to finish on a
		// later cycle, which is the behaviour under test.
		once.Do(func() {
			<-release
		})
		return &daemon.SnapshotFetchResponse{PaneID: testPane, Encoded: fx.st.encode()}, nil
	})

	fx.st.write("first\r\n")
	fx.f.output(testSession, testPane, 1, "first\r\n")
	eventually(t, "the first chunk", 2*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "first")
	})

	// Force a resync, then keep the pane talking while the fetch is stuck.
	fx.st.write("gapped\r\n")
	fx.f.output(testSession, testPane, 7, "gapped\r\n")
	eventually(t, "the fetch to be in flight", 2*time.Second, func() bool {
		return fx.f.callCount(daemon.VerbSnapshotFetch) >= 2
	})
	fx.st.write("while-fetching\r\n")
	fx.f.output(testSession, testPane, 8, "while-fetching\r\n")
	close(release)

	eventually(t, "the mirror to catch up with the authoritative grid", 5*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "while-fetching")
	})
	got := normalise(grid(t, fx.m))
	if got != normalise(fx.st.render()) {
		t.Fatalf("mirror:\n%s\nwant:\n%s", got, normalise(fx.st.render()))
	}
	for _, want := range []string{"first", "gapped", "while-fetching"} {
		if n := strings.Count(got, want); n != 1 {
			t.Errorf("%q appears %d times, want exactly 1:\n%s", want, n, got)
		}
	}
}

// TestBytesAlreadyInTheSnapshotAreNotAppliedTwice is the other half. The
// snapshot the daemon answers with ALREADY contains the chunk, and the event
// carrying it arrives afterwards — the frame order a daemon makes no promise
// about, because a response and an attachment's events are written by different
// goroutines. Applying both prints the text twice, and duplicated output in a
// terminal is indistinguishable from the agent having said it twice.
func TestBytesAlreadyInTheSnapshotAreNotAppliedTwice(t *testing.T) {
	fx := newFixture(t, 40, 8)
	fx.mirror(t)

	fx.st.write("settled\r\n")
	fx.f.output(testSession, testPane, 1, "settled\r\n")
	eventually(t, "the first chunk", 2*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "settled")
	})

	// A gap puts the pane in resync. The authoritative grid already holds the
	// chunk whose event is still in flight.
	fx.st.write("overtaken\r\n")
	fx.f.output(testSession, testPane, 5, "overtaken\r\n")
	eventually(t, "the resync to restore the grid", 3*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "overtaken")
	})

	// NOW the straggler arrives, carrying bytes the snapshot already had.
	fx.f.output(testSession, testPane, 5, "overtaken\r\n")
	fx.f.output(testSession, testPane, 4, "overtaken\r\n")

	// Give the pump time to do the wrong thing if it is going to.
	time.Sleep(100 * time.Millisecond)
	got := normalise(grid(t, fx.m))
	if n := strings.Count(got, "overtaken"); n != 1 {
		t.Fatalf("%q appears %d times after a straggler re-delivered it, want 1:\n%s", "overtaken", n, got)
	}
	if got != normalise(fx.st.render()) {
		t.Fatalf("mirror:\n%s\nwant:\n%s", got, normalise(fx.st.render()))
	}
}

// TestAFloodedPaneIsStillMirrored pins the ResyncMaxWait escape hatch. A pane
// that never goes quiet never gets a quiet window, and a mirror that waits for
// one would stay blank for exactly as long as the agent is busy.
func TestAFloodedPaneIsStillMirrored(t *testing.T) {
	fx := newFixture(t, 40, 8)
	fx.mirror(t)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Contiguous Seq from 2 on, but starting with a gap, so the pane enters
		// resync and then never falls silent.
		seq := uint64(2)
		for {
			select {
			case <-stop:
				return
			default:
			}
			fx.st.write("flood\r\n")
			fx.f.output(testSession, testPane, seq, "flood\r\n")
			seq++
			time.Sleep(2 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	eventually(t, "a flooded pane to be mirrored anyway", 5*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "flood")
	})
}

// ---------------------------------------------------------------------------
// 3. A dead daemon is not a dead pane
// ---------------------------------------------------------------------------

// TestADroppedConnectionKeepsTheLastKnownState is rule 2 of the package doc,
// and the whole reason the daemon exists: the panes are fine, this process just
// cannot see them. A client that reports them as exited, or blanks its mirror,
// tells the user their agents died when they did not.
func TestADroppedConnectionKeepsTheLastKnownState(t *testing.T) {
	fx := newFixture(t, 40, 6)
	fx.mirror(t)

	fx.st.write("still-running\r\n")
	fx.f.output(testSession, testPane, 1, "still-running\r\n")
	eventually(t, "output before the drop", 2*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "still-running")
	})

	before, err := fx.m.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	fx.f.hangUp()
	eventually(t, "the client to notice the drop", 2*time.Second, func() bool {
		return !fx.m.alive()
	})

	after, err := fx.m.List(context.Background())
	if err != nil {
		t.Fatalf("List after the drop must answer from the last known state, got %v", err)
	}
	if len(after) != len(before) || after[0].ID != before[0].ID {
		t.Fatalf("List after the drop = %+v, want the last known %+v", after, before)
	}
	info, err := fx.m.Get(context.Background(), testSession)
	if err != nil {
		t.Fatalf("Get after the drop: %v", err)
	}
	if info.Panes[0].Exited {
		t.Error("a pane is reported exited because the SOCKET died; the pane is fine")
	}
	if info.Panes[0].Geometry.ID != testPane {
		t.Errorf("geometry lost its pane id: %+v", info.Panes[0].Geometry)
	}

	// The mirror still answers, with the last grid the user saw.
	if !strings.Contains(grid(t, fx.m), "still-running") {
		t.Error("the mirror was blanked by a dropped connection")
	}

	// Mutating calls say what is actually wrong, and say it as ErrDisconnected
	// rather than as a missing session.
	werr := fx.m.Write(context.Background(), testSession, testPane, []byte("x"))
	if !errors.Is(werr, ErrDisconnected) {
		t.Errorf("Write after the drop = %v, want ErrDisconnected", werr)
	}
	if errors.Is(werr, session.ErrNoSession) || errors.Is(werr, session.ErrNoPane) {
		t.Errorf("Write after the drop blamed the session: %v", werr)
	}
	for name, err := range map[string]error{
		"Kill":      fx.m.Kill(context.Background(), testSession),
		"ClosePane": fx.m.ClosePane(context.Background(), testSession, testPane),
		"Focus":     fx.m.Focus(context.Background(), testSession, testPane),
		"Resize":    fx.m.Resize(context.Background(), testSession, "c", 100, 40),
	} {
		if !errors.Is(err, ErrDisconnected) {
			t.Errorf("%s after the drop = %v, want ErrDisconnected", name, err)
		}
	}
}

// TestADroppedConnectionEndsSubscriptionsRatherThanHangingThem: a channel that
// will never speak again must be closed, or a Console ranging over it waits
// forever with no way to know why.
func TestADroppedConnectionEndsSubscriptionsRatherThanHangingThem(t *testing.T) {
	fx := newFixture(t, 40, 6)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, stop, err := fx.m.Subscribe(ctx, testSession)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer stop()

	fx.f.hangUp()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("the subscription channel stayed open after the connection dropped")
		}
	}
}

// ---------------------------------------------------------------------------
// 4. A pane that exits keeps its final screen
// ---------------------------------------------------------------------------

func TestAnExitedPaneKeepsItsMirror(t *testing.T) {
	fx := newFixture(t, 40, 6)
	fx.mirror(t)

	fx.st.write("last words\r\n")
	fx.f.output(testSession, testPane, 1, "last words\r\n")
	eventually(t, "the final output", 2*time.Second, func() bool {
		return strings.Contains(grid(t, fx.m), "last words")
	})

	fx.st.mu.Lock()
	fx.st.exited = true
	fx.st.exitErr = "exit status 7"
	fx.st.mu.Unlock()
	fx.f.push(daemon.EventPaneExit, &daemon.PaneExitEvent{
		SessionID: testSession, PaneID: testPane, ExitCode: 7, ExitErr: "exit status 7",
	})

	eventually(t, "the exit to be recorded", 2*time.Second, func() bool {
		info, err := fx.m.Get(context.Background(), testSession)
		return err == nil && len(info.Panes) == 1 && info.Panes[0].Exited
	})
	info, err := fx.m.Get(context.Background(), testSession)
	if err != nil {
		t.Fatal(err)
	}
	if info.Panes[0].ExitErr != "exit status 7" {
		t.Errorf("ExitErr = %q, want %q", info.Panes[0].ExitErr, "exit status 7")
	}
	if !strings.Contains(grid(t, fx.m), "last words") {
		t.Error("the mirror of an exited pane was dropped; the final screen is usually why the user came looking")
	}
}

// TestAnExitIsRememberedWhenTheConnectionIsGone covers the other order: the
// exit event arrives, THEN the socket dies, so there is nobody left to ask. The
// cached state has to carry the exit, or a reconnecting Console shows a dead
// pane as running.
func TestAnExitIsRememberedWhenTheConnectionIsGone(t *testing.T) {
	fx := newFixture(t, 40, 6)
	if _, err := fx.m.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	fx.f.push(daemon.EventPaneExit, &daemon.PaneExitEvent{
		SessionID: testSession, PaneID: testPane, ExitCode: 7, ExitErr: "exit status 7",
	})
	// The cache is polled directly: Get re-reads the daemon while the socket is
	// up, and the point of this test is what remains once it is not.
	eventually(t, "the exit to reach the cache", 2*time.Second, func() bool {
		info, err := fx.m.cachedGet(testSession)
		return err == nil && info.Panes[0].Exited
	})
	fx.f.hangUp()
	eventually(t, "the client to notice the drop", 2*time.Second, func() bool {
		return !fx.m.alive()
	})
	info, err := fx.m.Get(context.Background(), testSession)
	if err != nil {
		t.Fatalf("Get after the drop: %v", err)
	}
	if !info.Panes[0].Exited || info.Panes[0].ExitErr != "exit status 7" {
		t.Errorf("cached pane after the drop = %+v, want exited with its exit error", info.Panes[0])
	}
}

// ---------------------------------------------------------------------------
// Close
// ---------------------------------------------------------------------------

// TestCloseDetachesAndKillsNothing is rule 3. A client going away must not end
// a session: that is the entire premise of the daemon.
func TestCloseDetachesAndKillsNothing(t *testing.T) {
	fx := newFixture(t, 40, 6)
	fx.mirror(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, _, err := fx.m.Subscribe(ctx, testSession)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	if err := fx.m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := fx.f.callCount(daemon.VerbSessionKill); n != 0 {
		t.Errorf("Close sent %d session.kill calls; it must send none", n)
	}
	if n := fx.f.callCount(daemon.VerbPaneClose); n != 0 {
		t.Errorf("Close sent %d pane.close calls; it must send none", n)
	}
	if n := fx.f.callCount(daemon.VerbDetach); n != 1 {
		t.Errorf("Close sent %d detach calls, want 1: an undetached viewport clamps the session to a terminal that has gone", n)
	}
	select {
	case _, ok := <-ch:
		if ok {
			// Draining one straggler is fine; the channel must be closed.
			select {
			case _, ok := <-ch:
				if ok {
					t.Error("the subscription outlived Close")
				}
			case <-time.After(time.Second):
				t.Error("the subscription channel was not closed by Close")
			}
		}
	case <-time.After(time.Second):
		t.Error("the subscription channel was not closed by Close")
	}
	if _, ok := fx.m.Backend(testSession, testPane); ok {
		t.Error("Backend still answers after Close")
	}
	if err := fx.m.Close(); err != nil {
		t.Errorf("Close twice: %v", err)
	}
}

// TestBackendIsFalseForAPaneWeHaveNeverHeardOf keeps Backend honest: inventing
// an emulator for an unknown pane would have a renderer paint a blank grid for
// a pane that may not exist.
func TestBackendIsFalseForAPaneWeHaveNeverHeardOf(t *testing.T) {
	fx := newFixture(t, 40, 6)
	if _, ok := fx.m.Backend("nope", "nope"); ok {
		t.Error("Backend answered for an unknown session")
	}
	if _, err := fx.m.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := fx.m.Backend(testSession, "not-a-pane"); ok {
		t.Error("Backend answered for an unknown pane")
	}
}

// TestGeometryComesBackFromTheSessionLayout is what lets a remote Console tile.
// A pane whose Geometry is zero is a pane the layout cannot place.
func TestGeometryComesBackFromTheSessionLayout(t *testing.T) {
	fx := newFixture(t, 40, 6)
	info, err := fx.m.Get(context.Background(), testSession)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Panes) != 1 {
		t.Fatalf("want one pane, got %d", len(info.Panes))
	}
	p := info.Panes[0]
	if p.Geometry.ID != p.ID {
		t.Errorf("Geometry.ID = %q, want the pane's own id %q", p.Geometry.ID, p.ID)
	}
	if !p.Geometry.Leaf {
		t.Error("a pane's layout node must be a leaf; a pane IS a layout leaf")
	}
	if info.Focused != testPane {
		t.Errorf("Focused = %q, want %q", info.Focused, testPane)
	}
}
