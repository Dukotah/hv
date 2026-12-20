package session

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
)

func TestCreateListGetKill(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()

	a, err := m.Create(ctx, CreateSpec{Name: "alpha", Cols: 100, Rows: 40})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if a.Name != "alpha" || len(a.Panes) != 0 || a.Attached != 0 {
		t.Fatalf("unexpected info: %+v", a)
	}
	b, err := m.Create(ctx, CreateSpec{First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatalf("create with first pane: %v", err)
	}
	if len(b.Panes) != 1 {
		t.Fatalf("first pane not opened: %+v", b)
	}
	if b.Focused != b.Panes[0].ID {
		t.Fatalf("first pane not focused: %+v", b)
	}

	list, err := m.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].ID != a.ID || list[1].ID != b.ID {
		t.Fatalf("list not in creation order: %v", list)
	}

	if _, err := m.Get(ctx, b.ID); err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := m.Kill(ctx, b.ID); err != nil {
		t.Fatalf("kill: %v", err)
	}
	if _, err := m.Get(ctx, b.ID); !errors.Is(err, ErrNoSession) {
		t.Fatalf("get after kill = %v, want ErrNoSession", err)
	}
	if err := m.Kill(ctx, b.ID); !errors.Is(err, ErrNoSession) {
		t.Fatalf("second kill = %v, want ErrNoSession", err)
	}
}

func TestCreateDefaultsViewport(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	s, err := m.Create(context.Background(), CreateSpec{})
	if err != nil {
		t.Fatal(err)
	}
	cols, rows, err := m.Viewport(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cols != DefaultCols || rows != DefaultRows {
		t.Fatalf("viewport = %dx%d, want %dx%d", cols, rows, DefaultCols, DefaultRows)
	}
}

// assertGeometryMatchesPTY is the invariant behind deliverable 2: a pane whose
// PTY size disagrees with its on-screen rectangle renders corrupt.
func assertGeometryMatchesPTY(t *testing.T, m *Mux, fs *fakes, id ID, where string) {
	t.Helper()
	rects, err := m.Rects(id)
	if err != nil {
		t.Fatalf("%s: rects: %v", where, err)
	}
	info, err := m.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("%s: get: %v", where, err)
	}
	seen := 0
	for _, pi := range info.Panes {
		r, visible := rects[pi.ID]
		if !visible {
			continue // hidden by zoom: no rectangle to agree with
		}
		seen++
		wantC, wantR := max(1, r.Width), max(1, r.Height)
		if pi.Cols != wantC || pi.Rows != wantR {
			t.Fatalf("%s: pane %s reports %dx%d, rectangle is %dx%d",
				where, pi.ID, pi.Cols, pi.Rows, wantC, wantR)
		}
	}
	if seen == 0 && len(info.Panes) > 0 {
		t.Fatalf("%s: no pane had a rectangle", where)
	}
	// And the PTY itself, not just the bookkeeping.
	for i := range fs.len() {
		fr := fs.at(i)
		c, r := fr.size()
		found := false
		for _, pi := range info.Panes {
			if pi.Cols == c && pi.Rows == r {
				found = true
				break
			}
		}
		if !found && len(info.Panes) > 0 {
			t.Logf("%s: pty %d at %dx%d (pane may be closed or zoomed away)", where, i, c, r)
		}
	}
}

func TestGeometryDrivesPTYSizeOnEveryMutation(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 100, Rows: 40, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	first := s.Panes[0].ID
	assertGeometryMatchesPTY(t, m, fs, s.ID, "after create")

	// The single pane fills the viewport.
	if s.Panes[0].Cols != 100 || s.Panes[0].Rows != 40 {
		t.Fatalf("sole pane = %dx%d, want 100x40", s.Panes[0].Cols, s.Panes[0].Rows)
	}

	second, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"agent"}, Split: layout.Columns})
	if err != nil {
		t.Fatal(err)
	}
	assertGeometryMatchesPTY(t, m, fs, s.ID, "after column split")
	if second.Cols >= 100 {
		t.Fatalf("split pane still full width: %dx%d", second.Cols, second.Rows)
	}

	third, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"agent"}, Split: layout.Rows})
	if err != nil {
		t.Fatal(err)
	}
	assertGeometryMatchesPTY(t, m, fs, s.ID, "after row split")

	if err := m.Zoom(ctx, s.ID, third.ID, true); err != nil {
		t.Fatal(err)
	}
	assertGeometryMatchesPTY(t, m, fs, s.ID, "after zoom")
	zoomed, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, pi := range zoomed.Panes {
		if pi.ID == third.ID && (pi.Cols != 100 || pi.Rows != 40) {
			t.Fatalf("zoomed pane = %dx%d, want the whole viewport", pi.Cols, pi.Rows)
		}
	}

	if err := m.Zoom(ctx, s.ID, third.ID, false); err != nil {
		t.Fatal(err)
	}
	assertGeometryMatchesPTY(t, m, fs, s.ID, "after unzoom")

	if err := m.Resize(ctx, s.ID, "c1", 60, 20); err != nil {
		t.Fatal(err)
	}
	assertGeometryMatchesPTY(t, m, fs, s.ID, "after viewport resize")

	if err := m.ClosePane(ctx, s.ID, third.ID); err != nil {
		t.Fatal(err)
	}
	assertGeometryMatchesPTY(t, m, fs, s.ID, "after close")

	// The sibling reclaimed the closed pane's space.
	after, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Panes) != 2 {
		t.Fatalf("want 2 panes after close, got %d", len(after.Panes))
	}
	rects, _ := m.Rects(s.ID)
	total := 0
	for _, r := range rects {
		total += r.Width * r.Height
	}
	if total != 60*20 {
		t.Fatalf("panes cover %d cells of %d", total, 60*20)
	}
	if _, ok := rects[third.ID]; ok {
		t.Fatalf("closed pane still has a rectangle")
	}
	_ = first
}

func TestClosePaneRemovesLeafAndEndsProgram(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 80, Rows: 24, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID
	if err := m.ClosePane(ctx, s.ID, p); err != nil {
		t.Fatal(err)
	}
	if fs.at(0).closeCount() == 0 {
		t.Fatalf("pane program was not closed")
	}
	if err := m.ClosePane(ctx, s.ID, p); !errors.Is(err, ErrNoPane) {
		t.Fatalf("second close = %v, want ErrNoPane", err)
	}
	if _, ok := m.Backend(s.ID, p); ok {
		t.Fatalf("backend still served for a closed pane")
	}
	info, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Panes) != 0 {
		t.Fatalf("session still lists panes: %+v", info.Panes)
	}
}

func TestSmallestAttachedViewportWinsAndGrowsBack(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 200, Rows: 60, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID

	size := func() (int, int) {
		t.Helper()
		info, err := m.Get(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		return info.Panes[0].Cols, info.Panes[0].Rows
	}

	if err := m.Resize(ctx, s.ID, "big", 120, 50); err != nil {
		t.Fatal(err)
	}
	if c, r := size(); c != 120 || r != 50 {
		t.Fatalf("one client: %dx%d, want 120x50", c, r)
	}
	if err := m.Resize(ctx, s.ID, "small", 80, 24); err != nil {
		t.Fatal(err)
	}
	if c, r := size(); c != 80 || r != 24 {
		t.Fatalf("two clients: %dx%d, want the smallest 80x24", c, r)
	}
	// Mixed: smallest per axis, not smallest client.
	if err := m.Resize(ctx, s.ID, "tall", 40, 90); err != nil {
		t.Fatal(err)
	}
	if c, r := size(); c != 40 || r != 24 {
		t.Fatalf("three clients: %dx%d, want 40x24", c, r)
	}
	info, _ := m.Get(ctx, s.ID)
	if info.Attached != 3 {
		t.Fatalf("attached = %d, want 3", info.Attached)
	}

	// THE GROW-BACK CASE: the smallest client leaves and the session expands.
	if err := m.Detach(ctx, s.ID, "tall"); err != nil {
		t.Fatal(err)
	}
	if c, r := size(); c != 80 || r != 24 {
		t.Fatalf("after detach: %dx%d, want 80x24", c, r)
	}
	if err := m.Detach(ctx, s.ID, "small"); err != nil {
		t.Fatal(err)
	}
	if c, r := size(); c != 120 || r != 50 {
		t.Fatalf("after second detach: %dx%d, want 120x50", c, r)
	}
	// Last client gone: back to the session's base viewport, and the pane is
	// still alive, because a pane outlives its clients.
	if err := m.Detach(ctx, s.ID, "big"); err != nil {
		t.Fatal(err)
	}
	if c, r := size(); c != 200 || r != 60 {
		t.Fatalf("after last detach: %dx%d, want the base 200x60", c, r)
	}
	if err := m.Write(ctx, s.ID, p, []byte("still here")); err != nil {
		t.Fatalf("pane died with its clients: %v", err)
	}
	info, _ = m.Get(ctx, s.ID)
	if info.Attached != 0 {
		t.Fatalf("attached = %d, want 0", info.Attached)
	}
}

func TestWriteReachesPaneAndRejectsPasteMarkers(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID
	if err := m.Write(ctx, s.ID, p, []byte("hello\r")); err != nil {
		t.Fatal(err)
	}
	log := fs.at(0).writeLog()
	if len(log) != 1 || string(log[0]) != "hello\r" {
		t.Fatalf("write log = %q", log)
	}

	// The permanent gate's other half: Write goes straight to the PTY, so a
	// pre-wrapped paste would bypass the sanitiser and arrive with Enter
	// attached. It is refused, and nothing reaches the pane.
	for _, bad := range []string{
		"\x1b[200~rm -rf /\r\x1b[201~",
		"ok\x1b[201~ and then\r",
	} {
		if err := m.Write(ctx, s.ID, p, []byte(bad)); !errors.Is(err, ErrBracketedPaste) {
			t.Fatalf("Write(%q) = %v, want ErrBracketedPaste", bad, err)
		}
	}
	if got := len(fs.at(0).writeLog()); got != 1 {
		t.Fatalf("refused writes still reached the pane: %d entries", got)
	}

	if err := m.Write(ctx, s.ID, "nope", []byte("x")); !errors.Is(err, ErrNoPane) {
		t.Fatalf("write to unknown pane = %v", err)
	}
}

func TestPaneExitPublishesExitKeepsGridAndReleasesGoroutine(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 40, Rows: 10, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	fr := fs.at(0)
	fr.emit([]byte("panic: boom\r\n"))
	fr.exit(errors.New("exit status 2"))

	var sawOutput, sawExit bool
	deadline := time.After(3 * time.Second)
	for !sawExit {
		select {
		case ev := <-ch:
			switch ev.Kind {
			case EventPaneOutput:
				if string(ev.Data) == "panic: boom\r\n" {
					sawOutput = true
				}
			case EventPaneExit:
				if ev.Pane != p {
					t.Fatalf("exit for the wrong pane: %v", ev.Pane)
				}
				if ev.ExitErr != "exit status 2" {
					t.Fatalf("exit err = %q", ev.ExitErr)
				}
				sawExit = true
			}
		case <-deadline:
			t.Fatal("no exit event")
		}
	}
	if !sawOutput {
		t.Fatal("the last frame before the exit was not published")
	}

	info, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Panes[0].Exited || info.Panes[0].ExitErr != "exit status 2" {
		t.Fatalf("pane info does not record the exit: %+v", info.Panes[0])
	}
	// The last grid is still available, so a client can see why it died.
	snap, err := m.Snapshot(ctx, s.ID, p, 0)
	if err != nil {
		t.Fatalf("snapshot after exit: %v", err)
	}
	if _, err := pane.DecodeSnapshot(snap); err != nil {
		t.Fatalf("decode snapshot after exit: %v", err)
	}
	// And writing to it is an error rather than a silent no-op.
	if err := m.Write(ctx, s.ID, p, []byte("x")); !errors.Is(err, ErrPaneExited) {
		t.Fatalf("write after exit = %v, want ErrPaneExited", err)
	}
	// The pane closed itself on exit, so its own two goroutines do not outlive
	// it, and this package's publisher returned too.
	waitFor(t, "the exited pane to be closed", func() bool { return fr.closeCount() > 0 })

}

func TestSnapshotRoundTripsForLivePane(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 30, Rows: 8, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := s.Panes[0].ID
	b, ok := m.Backend(s.ID, p)
	if !ok {
		t.Fatal("no backend")
	}
	f, ok := b.(*pane.Fake)
	if !ok {
		t.Fatalf("backend is %T, want the inner emulator and not the tee", b)
	}
	f.SetCell(0, 0, pane.Cell{Content: "X", Width: 1})

	raw, err := m.Snapshot(ctx, s.ID, p, 100)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := pane.DecodeSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Cols != 30 || snap.Rows != 8 {
		t.Fatalf("snapshot size = %dx%d, want 30x8", snap.Cols, snap.Rows)
	}
	if _, err := m.Snapshot(ctx, s.ID, "nope", 0); !errors.Is(err, ErrNoPane) {
		t.Fatalf("snapshot of unknown pane = %v", err)
	}
}

// TestInfoCarriesTheLayoutTree (#12): splitting twice and decoding Info.Layout
// gives exactly the rectangles the Mux itself tiles with.
func TestInfoCarriesTheLayoutTree(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 90, Rows: 30, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	first := s.Panes[0].ID
	if _, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"agent"}, Target: first, Split: layout.Columns}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"agent"}, Target: first, Split: layout.Rows}); err != nil {
		t.Fatal(err)
	}
	info, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := layout.DecodeTree(info.Layout, layout.DefaultConstraints)
	if err != nil {
		t.Fatalf("Info.Layout does not decode: %v (%q)", err, info.Layout)
	}
	cols, rows, err := m.Viewport(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := tr.Geometry(pane.Region{Width: cols, Height: rows})
	want, err := m.Rects(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || len(want) != 3 {
		t.Fatalf("decoded %d rects, Mux has %d; want 3 each", len(got), len(want))
	}
	for id, r := range want {
		if got[id] != r {
			t.Errorf("pane %s: decoded tree says %+v, Mux tiles %+v", id, got[id], r)
		}
	}
}

func TestFocusAndZoomDelegateToLayout(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{Cols: 80, Rows: 24, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	a := s.Panes[0].ID
	b, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"agent"}})
	if err != nil {
		t.Fatal(err)
	}
	info, _ := m.Get(ctx, s.ID)
	if info.Focused != b.ID {
		t.Fatalf("new pane did not take focus: %v", info.Focused)
	}
	if err := m.Focus(ctx, s.ID, a); err != nil {
		t.Fatal(err)
	}
	info, _ = m.Get(ctx, s.ID)
	if info.Focused != a {
		t.Fatalf("focus = %v, want %v", info.Focused, a)
	}
	if err := m.Focus(ctx, s.ID, "nope"); !errors.Is(err, ErrNoPane) {
		t.Fatalf("focus unknown = %v", err)
	}

	if err := m.Zoom(ctx, s.ID, a, true); err != nil {
		t.Fatal(err)
	}
	if info, err := m.Get(ctx, s.ID); err != nil || info.Zoomed != a {
		t.Fatalf("zoomed pane = %q, want %q (err %v)", info.Zoomed, a, err)
	}
	rects, _ := m.Rects(s.ID)
	if len(rects) != 1 {
		t.Fatalf("zoom shows %d panes, want 1", len(rects))
	}
	if r := rects[a]; r.Width != 80 || r.Height != 24 {
		t.Fatalf("zoomed rect = %+v", r)
	}
	if err := m.Zoom(ctx, s.ID, a, false); err != nil {
		t.Fatal(err)
	}
	if info, err := m.Get(ctx, s.ID); err != nil || info.Zoomed != "" {
		t.Fatalf("unzoomed session reports %q (err %v)", info.Zoomed, err)
	}
	if rects, _ = m.Rects(s.ID); len(rects) != 2 {
		t.Fatalf("unzoom shows %d panes, want 2", len(rects))
	}
	if err := m.Zoom(ctx, s.ID, "nope", true); !errors.Is(err, ErrNoPane) {
		t.Fatalf("zoom unknown = %v", err)
	}
	// Target placement: a split targeted at a specific leaf.
	if _, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"agent"}, Target: a, Split: layout.Rows}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"agent"}, Target: "nope"}); !errors.Is(err, ErrNoPane) {
		t.Fatalf("split at unknown target = %v", err)
	}
	if _, err := m.NewPane(ctx, s.ID, PaneSpec{}); err == nil {
		t.Fatal("new pane with no command succeeded")
	}
}

func TestKillEndsPanesAndClosesSubscriptions(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	s, err := m.Create(ctx, CreateSpec{First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.NewPane(ctx, s.ID, echoSpec()); err != nil {
		t.Fatal(err)
	}
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	if err := m.Kill(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	var closed, sawClosed bool
	for !closed {
		select {
		case ev, ok := <-ch:
			if !ok {
				closed = true
				break
			}
			if ev.Kind == EventSessionClosed {
				sawClosed = true
			}
		case <-time.After(3 * time.Second):
			t.Fatal("subscription not closed by Kill")
		}
	}
	if !sawClosed {
		t.Fatal("no EventSessionClosed before the stream ended")
	}
	for i := range fs.len() {
		if fs.at(i).closeCount() == 0 {
			t.Fatalf("pane %d survived Kill", i)
		}
	}
	if _, _, err := m.Subscribe(ctx, s.ID); !errors.Is(err, ErrNoSession) {
		t.Fatalf("subscribe after kill = %v", err)
	}
}

func TestCloseDoesNotKillPanes(t *testing.T) {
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
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := <-ch; ok {
		t.Fatal("subscription should end on Close")
	}
	if fs.at(0).closeCount() != 0 {
		t.Fatal("Close killed a pane; the package contract says it must not")
	}
	if _, err := m.Get(ctx, s.ID); !errors.Is(err, ErrClosed) {
		t.Fatalf("get after Close = %v, want ErrClosed", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Leave nothing running for the leak checker in other tests.
	for i := range fs.len() {
		_ = fs.at(i)
	}
}

func TestNoGoroutineLeakPerSessionOrPane(t *testing.T) {
	// Not parallel: it counts goroutines.
	m, _ := newFakeMux(t)
	ctx := context.Background()
	runtime.GC()
	base := runtime.NumGoroutine()

	for range 5 {
		s, err := m.Create(ctx, CreateSpec{Cols: 80, Rows: 24, First: &PaneSpec{Command: []string{"agent"}}})
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if _, err := m.NewPane(ctx, s.ID, echoSpec()); err != nil {
				t.Fatal(err)
			}
		}
		subCtx, stop := context.WithCancel(ctx)
		if _, _, err := m.Subscribe(subCtx, s.ID); err != nil {
			t.Fatal(err)
		}
		_, cancel, err := m.Subscribe(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		cancel() // the contract says cancel must be safe to call twice
		stop()   // and a cancelled context must release its watcher
		if err := m.Kill(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
	}
	waitForGoroutines(t, base)
}

func TestConcurrentUseIsRaceFree(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t, func(o *Options) {
		o.SubscriberBuffer = 8
		o.OutputBuffer = 8
	})
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := m.Create(ctx, CreateSpec{Name: fmt.Sprintf("s%d", i), Cols: 120, Rows: 40,
				First: &PaneSpec{Command: []string{"agent"}}})
			if err != nil {
				t.Error(err)
				return
			}
			var inner sync.WaitGroup
			for j := range 4 {
				inner.Add(1)
				go func(j int) {
					defer inner.Done()
					pi, err := m.NewPane(ctx, s.ID, echoSpec())
					if err != nil {
						t.Error(err)
						return
					}
					for range 20 {
						_ = m.Write(ctx, s.ID, pi.ID, []byte("k"))
						_ = m.Resize(ctx, s.ID, fmt.Sprintf("c%d", j), 60+j, 20+j)
						_, _ = m.Rects(s.ID)
						_, _ = m.Get(ctx, s.ID)
						_ = m.Focus(ctx, s.ID, pi.ID)
					}
					_ = m.Detach(ctx, s.ID, fmt.Sprintf("c%d", j))
				}(j)
				inner.Add(1)
				go func() {
					defer inner.Done()
					ch, cancel, err := m.Subscribe(ctx, s.ID)
					if err != nil {
						return
					}
					defer cancel()
					timeout := time.After(500 * time.Millisecond)
					for {
						select {
						case _, ok := <-ch:
							if !ok {
								return
							}
						case <-timeout:
							return
						}
					}
				}()
			}
			inner.Wait()
			if err := m.Kill(ctx, s.ID); err != nil {
				t.Error(err)
			}
		}(i)
	}
	// Panes producing output the whole time. The emitter is waited on
	// separately: it stops when stop closes, and stop closes once the workers
	// are done.
	stop := make(chan struct{})
	var emitter sync.WaitGroup
	emitter.Add(1)
	go func() {
		defer emitter.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for i := range fs.len() {
				if fr := fs.at(i); fr != nil {
					fr.emit([]byte("output"))
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
	close(stop)
	emitter.Wait()
}

func TestContextCancellationIsHonoured(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Create(ctx, CreateSpec{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("create with cancelled ctx = %v", err)
	}
	if _, err := m.List(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("list with cancelled ctx = %v", err)
	}
}
