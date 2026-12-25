package remote

// The smallest-attached-viewport rule, from the client side.
//
// [session.Manager.Resize] does not merely describe this rule, it demands a
// test for it: "An implementation must document and test this, including the
// case where the smallest client detaches and the session grows back." A
// Manager that only ever has one client in its own tests cannot have tested it,
// because the rule is about what TWO clients do to one session — and the half
// that actually breaks in practice is the second one, where a terminal goes
// away and the session has to grow back.
//
// These tests are deliberately end-to-end against a real daemon.Server and a
// real session.Mux. The rule is applied in the Mux, keyed by connection in the
// daemon, and joined by this package; a fake on either side would be asserting
// the test's own arithmetic.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
)

// twoClientRig is one daemon over one Mux that any number of Managers can dial,
// each on its OWN connection — which is what makes each one a separate client
// in the daemon's eyes.
type twoClientRig struct {
	mux *session.Mux
	ep  daemon.Endpoint
	t   *testing.T
}

func newTwoClientRig(t *testing.T) *twoClientRig {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("this test runs a POSIX shell in a PTY")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skipf("no /bin/sh: %v", err)
	}

	mux := session.New()
	t.Cleanup(func() { _ = mux.Close() })

	ep := testEndpoint(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport:        daemon.DefaultTransport(),
		Endpoint:         ep,
		Logger:           quiet,
		Version:          "viewport-test",
		HandshakeTimeout: 5 * time.Second,
		WriteTimeout:     10 * time.Second,
		Manager:          mux,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return")
		}
	})
	return &twoClientRig{mux: mux, ep: ep, t: t}
}

// client dials a new connection and returns a Manager on it, plus a close that
// shuts the Manager WITHOUT closing the socket.
//
// Not closing the socket is the whole point. A daemon releases every viewport a
// connection holds when that connection drops, so a test that closed the socket
// would pass no matter what Manager.Close did. Manager.Close documents that it
// detaches politely "while the socket is still up, so the daemon gives this
// client's viewport back"; this is the harness that can tell whether it does.
func (r *twoClientRig) client(name string) (*Manager, func()) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cli, err := daemon.Dial(ctx, daemon.ClientOptions{Endpoint: r.ep, Name: name})
	if err != nil {
		r.t.Fatalf("dial %s: %v", name, err)
	}
	r.t.Cleanup(func() { _ = cli.Close() })
	m := New(cli, Options{
		Name:          name,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		ResyncSettle:  5 * time.Millisecond,
		ResyncMaxWait: 100 * time.Millisecond,
	})
	r.t.Cleanup(func() { _ = m.Close() })
	return m, func() {
		if err := m.Close(); err != nil {
			r.t.Errorf("%s Close: %v", name, err)
		}
	}
}

func paneSize(t *testing.T, m *Manager, id session.ID) (cols, rows int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := m.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(info.Panes) == 0 {
		t.Fatal("no panes")
	}
	return info.Panes[0].Cols, info.Panes[0].Rows
}

// TestTwoClientsClampTheSessionToTheSmallerViewport is the first half of the
// rule. Two terminals on one session at different sizes must leave the panes at
// the smaller one; anything larger draws off the edge of the smaller terminal.
func TestTwoClientsClampTheSessionToTheSmallerViewport(t *testing.T) {
	rig := newTwoClientRig(t)
	big, _ := rig.client("big")
	small, _ := rig.client("small")
	ctx := context.Background()

	info, err := big.Create(ctx, session.CreateSpec{
		Name: "shared", Cols: 120, Rows: 40,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 30"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := big.Resize(ctx, info.ID, "ignored", 120, 40); err != nil {
		t.Fatalf("big Resize: %v", err)
	}
	eventually(t, "the only client's viewport to be applied", 5*time.Second, func() bool {
		c, r := paneSize(t, big, info.ID)
		return c == 120 && r == 40
	})

	// A second, smaller client joins. The session must shrink to it.
	if err := small.Resize(ctx, info.ID, "ignored", 60, 20); err != nil {
		t.Fatalf("small Resize: %v", err)
	}
	eventually(t, "the session to clamp to the smaller client", 5*time.Second, func() bool {
		c, r := paneSize(t, big, info.ID)
		return c == 60 && r == 20
	})

	// And both clients agree about it: a remote Console that disagreed with the
	// daemon about a pane's size tiles its own grid wrong.
	c, r := paneSize(t, small, info.ID)
	if c != 60 || r != 20 {
		t.Errorf("the small client sees %dx%d, want 60x20", c, r)
	}
}

// TestTheSessionGrowsBackWhenTheSmallestClientCloses is the half the interface
// singles out, and the half that goes wrong: a terminal that has gone must stop
// constraining the session.
//
// The bug this catches is specific. Manager.Close detaches the sessions in its
// attach table, and that table is filled by Subscribe — not by Resize. A client
// that registered a viewport and never subscribed therefore left the daemon
// holding its size forever, so the moment one terminal of a pair closed without
// having subscribed, every other terminal stayed clamped to the dead one's
// width until the process itself exited.
func TestTheSessionGrowsBackWhenTheSmallestClientCloses(t *testing.T) {
	rig := newTwoClientRig(t)
	big, _ := rig.client("big")
	small, closeSmall := rig.client("small")
	ctx := context.Background()

	info, err := big.Create(ctx, session.CreateSpec{
		Name: "shared", Cols: 120, Rows: 40,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 30"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := big.Resize(ctx, info.ID, "ignored", 120, 40); err != nil {
		t.Fatalf("big Resize: %v", err)
	}
	if err := small.Resize(ctx, info.ID, "ignored", 60, 20); err != nil {
		t.Fatalf("small Resize: %v", err)
	}
	eventually(t, "the session to clamp to the smaller client", 5*time.Second, func() bool {
		c, r := paneSize(t, big, info.ID)
		return c == 60 && r == 20
	})

	// The small terminal goes away. Its socket stays up, exactly as it does for
	// a Console that closes one Manager and keeps its connection.
	closeSmall()

	eventually(t, "the session to grow back to the remaining client", 5*time.Second, func() bool {
		c, r := paneSize(t, big, info.ID)
		return c == 120 && r == 40
	})
}

// TestCloseGivesBackAViewportItOnlyEverResized is the same defect at the unit
// level, where the assertion can be exact: Close must send a detach for a
// session this Manager constrained, even though it never subscribed to it.
//
// Resize is the verb that registers a viewport with the daemon, so Resize is
// what has to make this Manager attached enough to give it back. Asserting on
// the detach count rather than on a pane size is what makes this a test of the
// client's obligation and not of the daemon's arithmetic.
func TestCloseGivesBackAViewportItOnlyEverResized(t *testing.T) {
	fx := newFixture(t, 40, 6)
	fx.f.handle(daemon.VerbPaneResize, func(json.RawMessage) (any, *daemon.Error) {
		return &daemon.PaneResizeResponse{Cols: 80, Rows: 24}, nil
	})

	if err := fx.m.Resize(context.Background(), testSession, "ignored", 80, 24); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if err := fx.m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := fx.f.callCount(daemon.VerbDetach); n != 1 {
		t.Errorf("Close sent %d detach calls after a Resize, want 1: a viewport that is "+
			"never given back clamps the session to a terminal that has gone", n)
	}
}

// TestResizeDoesNotReAttachOnEveryCall keeps the fix for the above honest. A
// Console resizes on every window-size change, and an attach is a round trip
// plus an event subscription on the daemon: one per keystroke-speed resize
// would be a self-inflicted flood.
func TestResizeDoesNotReAttachOnEveryCall(t *testing.T) {
	fx := newFixture(t, 40, 6)
	fx.f.handle(daemon.VerbPaneResize, func(json.RawMessage) (any, *daemon.Error) {
		return &daemon.PaneResizeResponse{Cols: 80, Rows: 24}, nil
	})
	for i := 0; i < 5; i++ {
		if err := fx.m.Resize(context.Background(), testSession, "ignored", 80+i, 24); err != nil {
			t.Fatalf("Resize %d: %v", i, err)
		}
	}
	if n := fx.f.callCount(daemon.VerbAttach); n != 1 {
		t.Errorf("five Resizes sent %d attach calls, want 1", n)
	}
}

// TestAnAttachThatLandsAfterCloseIsGivenBack closes the other end of the hole
// the two tests above fixed.
//
// Close takes the attachments it knows about and detaches them. An attach round
// trip that was already in flight lands AFTER that, so its attachment — and the
// viewport the daemon hangs off it — was recorded into a Manager that nobody
// will ever close again. On a socket the Manager does not own, which is the
// documented arrangement, nothing else releases it: the session stays clamped
// to a terminal that has already gone, which is the exact failure Close exists
// to prevent.
func TestAnAttachThatLandsAfterCloseIsGivenBack(t *testing.T) {
	fx := newFixture(t, 40, 6)

	release := make(chan struct{})
	attaching := make(chan struct{})
	var once sync.Once
	fx.f.handle(daemon.VerbAttach, func(json.RawMessage) (any, *daemon.Error) {
		once.Do(func() {
			close(attaching)
			<-release
		})
		return &daemon.AttachResponse{AttachID: "a1", Session: fx.st.sessionInfo()}, nil
	})
	fx.f.handle(daemon.VerbPaneResize, func(json.RawMessage) (any, *daemon.Error) {
		return &daemon.PaneResizeResponse{Cols: 80, Rows: 24}, nil
	})

	resized := make(chan error, 1)
	go func() {
		resized <- fx.m.Resize(context.Background(), testSession, "ignored", 80, 24)
	}()
	<-attaching

	if err := fx.m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(release)

	// Resize must fail: the Manager is closed, so it has no business holding a
	// viewport, and reporting success would tell a caller its size was applied.
	if err := <-resized; !errors.Is(err, ErrClosed) {
		t.Errorf("Resize racing Close = %v, want ErrClosed", err)
	}
	eventually(t, "the late attachment to be detached", 3*time.Second, func() bool {
		return fx.f.callCount(daemon.VerbDetach) == 1
	})
}

// TestReleaseViewportGivesTheSizeBackAndKeepsListening is the overseer panel's
// close (internal/ui overseer.go): one client gives its viewport for a session
// back while staying connected and still subscribed. The session must grow
// back to the other client's size, and the subscription must keep delivering
// the session's output afterwards, from a mirror that paints it.
func TestReleaseViewportGivesTheSizeBackAndKeepsListening(t *testing.T) {
	rig := newTwoClientRig(t)
	big, _ := rig.client("big")
	small, _ := rig.client("small")
	ctx := context.Background()

	info, err := big.Create(ctx, session.CreateSpec{
		Name: "shared", Cols: 120, Rows: 40,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "while :; do echo tick; sleep 0.1; done"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := big.Resize(ctx, info.ID, "ignored", 120, 40); err != nil {
		t.Fatalf("big Resize: %v", err)
	}
	events, cancel, err := small.Subscribe(ctx, info.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer cancel()
	if err := small.Resize(ctx, info.ID, "ignored", 60, 20); err != nil {
		t.Fatalf("small Resize: %v", err)
	}
	eventually(t, "the session to clamp to the smaller client", 5*time.Second, func() bool {
		c, r := paneSize(t, big, info.ID)
		return c == 60 && r == 20
	})

	if err := small.ReleaseViewport(ctx, info.ID, "ignored"); err != nil {
		t.Fatalf("ReleaseViewport: %v", err)
	}
	eventually(t, "the session to grow back to the other client", 5*time.Second, func() bool {
		c, r := paneSize(t, big, info.ID)
		return c == 120 && r == 40
	})

	// Still listening: output after the release arrives on the same stream.
	for len(events) > 0 {
		<-events
	}
	deadline := time.After(5 * time.Second)
	for got := false; !got; {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("the subscription ended with the release")
			}
			got = ev.Kind == session.EventPaneOutput && len(ev.Data) > 0
		case <-deadline:
			t.Fatal("no output reached the subscriber after the release")
		}
	}
	// And a backend for the pane paints it again at the new size.
	if len(info.Panes) == 0 {
		t.Fatal("no panes")
	}
	be, ok := small.Backend(info.ID, info.Panes[0].ID)
	if !ok {
		t.Fatal("no backend after the release")
	}
	eventually(t, "the mirror to follow the session's new size", 5*time.Second, func() bool {
		c, r := be.Size()
		return c == 120 && r == 40
	})

	// Releasing what is not held is a no-op, not an error.
	if err := small.ReleaseViewport(ctx, info.ID, "ignored"); err != nil {
		t.Fatalf("a second release: %v", err)
	}
}
