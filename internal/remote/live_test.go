package remote

// The only test that proves this package works.
//
// Everything in mirror_test.go drives the Manager from a fake socket, because
// that is the only way to choose the frame order the ordering rules are about.
// This file does the opposite: a real daemon.Server, a real session.Mux, a real
// PTY running a real shell, and the assertion that the local mirror's grid says
// what the program actually printed. If this fails, the package is decoration.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

type liveRig struct {
	mux *session.Mux
	m   *Manager
}

func newLiveRig(t *testing.T) *liveRig {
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
		Version:          "live-test",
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

	dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dcancel()
	cli, err := daemon.Dial(dctx, daemon.ClientOptions{Endpoint: ep, Name: "live-test"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	m := New(cli, Options{
		Name:          "live-test",
		Logger:        quiet,
		ResyncSettle:  5 * time.Millisecond,
		ResyncMaxWait: 100 * time.Millisecond,
	})
	t.Cleanup(func() { _ = m.Close() })
	return &liveRig{mux: mux, m: m}
}

func renderOf(t *testing.T, m *Manager, id session.ID, p session.PaneID) string {
	t.Helper()
	b, ok := m.Backend(id, p)
	if !ok {
		t.Fatalf("no mirror for %s/%s", id, p)
	}
	r, ok := b.(interface{ Render() string })
	if !ok {
		t.Fatalf("the mirror is not renderable")
	}
	return r.Render()
}

// TestALiveDaemonsPaneShowsUpInTheMirror is the acceptance test for the whole
// package: a pane started through the protocol, printing through a real PTY,
// read back out of a LOCAL emulator that never saw the PTY.
func TestALiveDaemonsPaneShowsUpInTheMirror(t *testing.T) {
	rig := newLiveRig(t)
	ctx := context.Background()

	info, err := rig.m.Create(ctx, session.CreateSpec{
		Name: "live", Cols: 60, Rows: 10,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c",
			`printf "mirror-marker-alpha\r\n"; sleep 30`}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(info.Panes) != 1 {
		t.Fatalf("want one pane, got %d", len(info.Panes))
	}
	pid := info.Panes[0].ID

	// Subscribing is what attaches, which is what makes the daemon push this
	// session's output down the socket at all.
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	events, stop, err := rig.m.Subscribe(sctx, info.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer stop()

	eventually(t, "the pane's own output to reach the mirror", 10*time.Second, func() bool {
		return strings.Contains(renderOf(t, rig.m, info.ID, pid), "mirror-marker-alpha")
	})

	// A subscriber saw it too, which is what makes a Console repaint.
	sawOutput := false
	drain := time.After(2 * time.Second)
	for !sawOutput {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("the subscription ended early")
			}
			if ev.Kind == session.EventPaneOutput && ev.Pane == pid {
				sawOutput = true
			}
		case <-drain:
			t.Fatal("no pane output reached the subscriber")
		}
	}

	// Writing goes the other way: into the real PTY, echoed by the real shell,
	// back through the real fan-out, into the mirror.
	if err := rig.m.Write(ctx, info.ID, pid, []byte("\x04")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Geometry is populated, which is what lets a remote Console tile.
	got, err := rig.m.Get(ctx, info.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Panes[0].Geometry.ID != pid {
		t.Errorf("Geometry.ID = %q, want %q", got.Panes[0].Geometry.ID, pid)
	}
	if !got.Panes[0].Geometry.Leaf {
		t.Error("a single pane's layout node must be a leaf")
	}
	if got.Panes[0].Cols != 60 || got.Panes[0].Rows != 10 {
		t.Errorf("pane size = %dx%d, want 60x10", got.Panes[0].Cols, got.Panes[0].Rows)
	}
}

// TestALiveSplitTilesAndFocusesThroughTheProtocol exercises the layout verbs
// against the real tree. A remote client that cannot split, focus or zoom is a
// viewer, not a multiplexer.
func TestALiveSplitTilesAndFocusesThroughTheProtocol(t *testing.T) {
	rig := newLiveRig(t)
	ctx := context.Background()

	info, err := rig.m.Create(ctx, session.CreateSpec{
		Name: "split", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 30"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	first := info.Panes[0].ID

	secondInfo, err := rig.m.NewPane(ctx, info.ID, session.PaneSpec{
		Command: []string{"/bin/sh", "-c", `printf "second-pane-marker\r\n"; sleep 30`},
		Target:  first,
		Split:   layout.Columns,
	})
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	second := secondInfo.ID

	got, err := rig.m.Get(ctx, info.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.Panes) != 2 {
		t.Fatalf("want two panes, got %d", len(got.Panes))
	}
	// Two panes side by side: each carries its own leaf node, and both name the
	// same parent, which is the split the layout tree made.
	var parents []layout.ID
	for _, p := range got.Panes {
		if p.Geometry.ID != p.ID {
			t.Errorf("pane %s has geometry for %s; the nodes were matched by position, not by id", p.ID, p.Geometry.ID)
		}
		if !p.Geometry.Leaf {
			t.Errorf("pane %s is not a leaf", p.ID)
		}
		parents = append(parents, p.Geometry.Parent)
	}
	if parents[0] == "" || parents[0] != parents[1] {
		t.Errorf("split panes have parents %v; two siblings share one parent", parents)
	}
	// The whole tree crosses the socket too (#12), and it is the daemon's own:
	// decoded here, it tiles exactly as the Mux on the far side does.
	tr, err := layout.DecodeTree(got.Layout, layout.DefaultConstraints)
	if err != nil {
		t.Fatalf("Info.Layout over the protocol does not decode: %v (%q)", err, got.Layout)
	}
	// Moving the divider over the protocol (#13) resizes the panes on the far
	// side, and the new ratio comes back in the tree.
	widthBefore := got.Panes[0].Cols
	if err := rig.m.SetRatio(ctx, info.ID, tr.Root(), 0.7); err != nil {
		t.Fatalf("SetRatio: %v", err)
	}
	moved, err := rig.m.Get(ctx, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mt, err := layout.DecodeTree(moved.Layout, layout.DefaultConstraints); err != nil {
		t.Fatal(err)
	} else if ri, _ := mt.Info(mt.Root()); ri.Ratio < 0.69 || ri.Ratio > 0.71 {
		t.Errorf("ratio after SetRatio(0.7) = %v", ri.Ratio)
	}
	if moved.Panes[0].Cols <= widthBefore {
		t.Errorf("first pane is %d columns after growing it; was %d", moved.Panes[0].Cols, widthBefore)
	}
	if err := rig.m.SetRatio(ctx, info.ID, tr.Root(), 0.5); err != nil {
		t.Fatalf("SetRatio back: %v", err)
	}
	if err := rig.m.SetRatio(ctx, info.ID, "no-such-split", 0.5); err == nil {
		t.Error("SetRatio on a split that does not exist succeeded")
	}
	if want, err := rig.mux.Rects(info.ID); err != nil {
		t.Fatal(err)
	} else {
		cols, rows, _ := rig.mux.Viewport(info.ID)
		decoded := tr.Geometry(pane.Region{Width: cols, Height: rows})
		for id, r := range want {
			if decoded[id] != r {
				t.Errorf("pane %s: tree from the wire says %+v, the daemon tiles %+v", id, decoded[id], r)
			}
		}
	}
	// Columns must have narrowed the panes, which is the layout actually
	// tiling rather than the client guessing.
	if got.Panes[0].Cols >= 80 {
		t.Errorf("pane is still %d columns wide after a vertical split", got.Panes[0].Cols)
	}

	if err := rig.m.Focus(ctx, info.ID, second); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	got, err = rig.m.Get(ctx, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Focused != second {
		t.Errorf("Focused = %q, want %q", got.Focused, second)
	}

	if err := rig.m.Zoom(ctx, info.ID, second, true); err != nil {
		t.Fatalf("Zoom: %v", err)
	}
	sessions, err := rig.m.List(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].ID != info.ID || sessions[0].Zoomed != second {
		t.Fatalf("zoomed session list = %+v (err %v)", sessions, err)
	}
	got, err = rig.m.Get(ctx, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got.Panes {
		if p.ID == second && p.Cols < 80 {
			t.Errorf("the zoomed pane is %d columns wide, want the full %d", p.Cols, 80)
		}
	}
	if err := rig.m.Zoom(ctx, info.ID, second, false); err != nil {
		t.Fatalf("Unzoom: %v", err)
	}
	if restored, err := rig.m.Get(ctx, info.ID); err != nil || restored.Zoomed != "" {
		t.Fatalf("unzoomed session = %+v (err %v)", restored, err)
	}

	// The second pane's own output reaches its own mirror, so the two mirrors
	// are not crossed.
	if _, _, err := func() (<-chan session.Event, func(), error) {
		return rig.m.Subscribe(ctx, info.ID)
	}(); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	eventually(t, "the second pane's output in its own mirror", 10*time.Second, func() bool {
		return strings.Contains(renderOf(t, rig.m, info.ID, second), "second-pane-marker")
	})
	if strings.Contains(renderOf(t, rig.m, info.ID, first), "second-pane-marker") {
		t.Error("one pane's output landed in another pane's mirror")
	}

	if err := rig.m.ClosePane(ctx, info.ID, second); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
	eventually(t, "the closed pane to disappear", 5*time.Second, func() bool {
		got, err := rig.m.Get(ctx, info.ID)
		return err == nil && len(got.Panes) == 1
	})
}

// TestALiveResizeIsTheDaemonsToApply pins the rule that this client does NOT
// second-guess the smallest-attached-viewport minimum. It registers a viewport
// and asserts the daemon applied it; the minimum across clients is the
// daemon's, and a client that computed one locally would be guessing at the
// half it cannot see.
func TestALiveResizeIsTheDaemonsToApply(t *testing.T) {
	rig := newLiveRig(t)
	ctx := context.Background()

	info, err := rig.m.Create(ctx, session.CreateSpec{
		Name: "resize", Cols: 100, Rows: 40,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 30"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The client argument is ignored on purpose: the daemon keys a viewport by
	// connection. Passing two different names from one Manager must still be
	// one viewport, not two.
	if err := rig.m.Resize(ctx, info.ID, "pretend-client-a", 70, 20); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	eventually(t, "the daemon to apply the viewport", 5*time.Second, func() bool {
		got, err := rig.m.Get(ctx, info.ID)
		return err == nil && got.Panes[0].Cols == 70 && got.Panes[0].Rows == 20
	})

	// A second, SMALLER viewport from the same Manager replaces the first
	// rather than being minimised against it, because it is the same client.
	if err := rig.m.Resize(ctx, info.ID, "pretend-client-b", 90, 30); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	eventually(t, "the viewport to be replaced, not minimised", 5*time.Second, func() bool {
		got, err := rig.m.Get(ctx, info.ID)
		return err == nil && got.Panes[0].Cols == 90 && got.Panes[0].Rows == 30
	})

	// A non-positive size is accepted and NOT sent: pane.resize refuses one,
	// and this process gives its viewport back by detaching.
	if err := rig.m.Resize(ctx, info.ID, "pretend-client-b", 0, 0); err != nil {
		t.Errorf("Resize(0,0) = %v, want nil", err)
	}
}

// TestALiveKillEndsTheSessionAndOnlyThen is the one call allowed to end panes,
// and the proof that nothing else does: the mirror is dropped with the session,
// but only because the session was killed on purpose.
func TestALiveKillEndsTheSessionAndOnlyThen(t *testing.T) {
	rig := newLiveRig(t)
	ctx := context.Background()

	info, err := rig.m.Create(ctx, session.CreateSpec{
		Name: "kill", Cols: 60, Rows: 10,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 30"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pid := info.Panes[0].ID
	if _, ok := rig.m.Backend(info.ID, pid); !ok {
		t.Fatal("no mirror for the new pane")
	}

	if err := rig.m.Kill(ctx, info.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if _, ok := rig.m.Backend(info.ID, pid); ok {
		t.Error("the mirror of a killed session is still being handed out")
	}
	if _, err := rig.m.Get(ctx, info.ID); err == nil {
		t.Error("Get still answers for a killed session")
	}
	// And the Manager's own view agrees with the daemon's.
	live, err := rig.mux.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range live {
		if s.ID == info.ID {
			t.Error("the session survived Kill on the daemon side")
		}
	}
}

// TestALivePaneThatExitsKeepsItsFinalScreen is rule 4 against the real thing:
// the program ends, the mirror stays readable, and the pane is reported exited
// rather than quietly vanishing.
func TestALivePaneThatExitsKeepsItsFinalScreen(t *testing.T) {
	rig := newLiveRig(t)
	ctx := context.Background()

	info, err := rig.m.Create(ctx, session.CreateSpec{
		Name: "exiter", Cols: 60, Rows: 10,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c",
			`printf "final-screen-marker\r\n"; sleep 0.2; exit 7`}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pid := info.Panes[0].ID

	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	if _, stop, err := rig.m.Subscribe(sctx, info.ID); err != nil {
		t.Fatalf("Subscribe: %v", err)
	} else {
		defer stop()
	}

	eventually(t, "the pane's last words", 10*time.Second, func() bool {
		return strings.Contains(renderOf(t, rig.m, info.ID, pid), "final-screen-marker")
	})
	eventually(t, "the exit to be reported", 10*time.Second, func() bool {
		got, err := rig.m.Get(ctx, info.ID)
		return err == nil && len(got.Panes) == 1 && got.Panes[0].Exited
	})
	if !strings.Contains(renderOf(t, rig.m, info.ID, pid), "final-screen-marker") {
		t.Error("the final screen was lost when the pane exited; it is usually the reason the user came looking")
	}
	// The STATUS, not just the fact. The shell above exits 7, and a client that
	// cannot tell 7 from 0 cannot tell a crashed agent from a finished one —
	// which is the entire reason the field crosses the wire.
	got, err := rig.m.Get(ctx, info.ID)
	if err != nil {
		t.Fatalf("Get after exit: %v", err)
	}
	if got.Panes[0].ExitCode != 7 {
		t.Errorf("remote ExitCode = %d; want 7 (the real shell exited 7)", got.Panes[0].ExitCode)
	}
}

// One pane has identical geometry in both states. The reader never sent
// pane.zoom, so the session list is the only source of the zoomed pane ID.
func TestZoomIsVisibleToAnotherClient(t *testing.T) {
	rig := newTwoClientRig(t)
	writer, _ := rig.client("writer")
	reader, _ := rig.client("reader")
	ctx := context.Background()
	info, err := writer.Create(ctx, session.CreateSpec{
		Name: "shared", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 30"}},
	})
	if err != nil || len(info.Panes) != 1 {
		t.Fatalf("create = %+v, err %v", info, err)
	}
	id := info.Panes[0].ID
	for _, want := range []session.PaneID{id, ""} {
		if err := writer.Zoom(ctx, info.ID, id, want != ""); err != nil {
			t.Fatal(err)
		}
		all, err := reader.List(ctx)
		if err != nil || len(all) != 1 || all[0].Zoomed != want {
			t.Fatalf("want zoomed %q, list = %+v (err %v)", want, all, err)
		}
	}
}
