package ui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// These tests are issue #12: a split session's rectangles come from its layout
// tree, carried in session.Info.Layout, on a Manager that implements neither
// PaneGeometry nor PaneLayout — which is what session.Mux and the daemon client
// are.

// rearrange replaces the fake's tree with one the provisional tiling would
// never guess: a then b side by side at 30/70, and c stacked under b at 25/75.
func rearrange(t *testing.T, m *fakeManager) *layout.Tree {
	t.Helper()
	tr, err := layout.New("a", layout.DefaultConstraints)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.SplitRatio("a", layout.Columns, "b", false, 0.3); err != nil {
		t.Fatal(err)
	}
	if err := tr.SplitRatio("b", layout.Rows, "c", false, 0.25); err != nil {
		t.Fatal(err)
	}
	_ = tr.SetFocus("a")
	m.mu.Lock()
	m.tree = tr
	m.mu.Unlock()
	return tr
}

func TestASplitSessionIsDrawnFromItsTree(t *testing.T) {
	m := newFakeManager(t, 3, 100, 31)
	m.sendLayout = true
	tr := rearrange(t, m)
	pv := openPlainView(t, m, 100, 31)
	out := ansi.Strip(pv.render())

	want := tr.Geometry(pv.outer())
	if len(pv.slots) != len(want) {
		t.Fatalf("%d slots drawn, the tree has %d panes", len(pv.slots), len(want))
	}
	for _, s := range pv.slots {
		if s.outer != want[s.id] {
			t.Errorf("pane %s drawn at %+v, the tree says %+v", s.id, s.outer, want[s.id])
		}
	}
	if strings.Contains(out, "provisional") {
		t.Fatalf("a layout the daemon reported was labelled provisional:\n%s", out)
	}
	// And it is not the guess: under the provisional tiling a and b split the
	// width in half.
	if guess := provisionalRects(m.info(), pv.outer()); guess["a"] == want["a"] {
		t.Fatal("the test tree is the provisional one, so it proves nothing")
	}
}

func TestARatioChangeRepaintsTheSplit(t *testing.T) {
	m := newFakeManager(t, 3, 100, 31)
	m.sendLayout = true
	tr := rearrange(t, m)
	pv := openPlainView(t, m, 100, 31)
	pv.render()
	before := pv.slots[0].outer

	m.mu.Lock()
	root := tr.Root()
	if err := tr.SetRatio(root, 0.6); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	m.mu.Unlock()
	pv.sync(context.Background())
	pv.render()
	if pv.slots[0].outer == before {
		t.Fatalf("pane a still at %+v after its split moved", before)
	}
	if want := tr.Geometry(pv.outer())["a"]; pv.slots[0].outer != want {
		t.Fatalf("pane a at %+v, the tree says %+v", pv.slots[0].outer, want)
	}
}

func TestAZoomedTreeShowsOnePane(t *testing.T) {
	m := newFakeManager(t, 3, 100, 31)
	m.sendLayout = true
	rearrange(t, m)
	if err := m.Zoom(context.Background(), m.id, "c", true); err != nil {
		t.Fatal(err)
	}
	pv := openPlainView(t, m, 100, 31)
	pv.render()
	if len(pv.slots) != 1 || pv.slots[0].id != "c" || pv.slots[0].outer != pv.outer() {
		t.Fatalf("zoomed tree drew %+v", pv.slots)
	}
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "zoomed: 1 of 3 panes") {
		t.Fatalf("nothing says two panes are hidden:\n%s", out)
	}
	// And with agent tabs on the status row, which draws its own bits.
	pv.tabs = []paneTab{{sid: m.id}}
	pv.full = true
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "zoomed: 1 of 3 panes") {
		t.Fatalf("the tab row hides the zoom:\n%s", out)
	}
}

// TestATreeThatDisagreesWithThePanesIsNotDrawn: a tree naming a pane the
// session does not list would put one agent's screen in another's rectangle.
func TestATreeThatDisagreesWithThePanesIsNotDrawn(t *testing.T) {
	stranger, err := layout.New("a", layout.DefaultConstraints)
	if err != nil {
		t.Fatal(err)
	}
	if err := stranger.Add("z", layout.Columns); err != nil {
		t.Fatal(err)
	}
	enc, _ := stranger.EncodeTree()
	info := session.Info{
		Panes:  []session.PaneInfo{{ID: "a"}, {ID: "b"}},
		Layout: enc,
	}
	if treeOf(info) != nil {
		t.Fatal("a tree with a pane the session does not have was accepted")
	}
	info.Layout = []byte("{not json")
	if treeOf(info) != nil {
		t.Fatal("an undecodable tree was accepted")
	}
	info.Layout = nil
	if treeOf(info) != nil {
		t.Fatal("no tree was turned into one")
	}
	// The view falls back to the labelled guess, never to nothing.
	rs, note := (&paneView{}).rects(info, pane.Region{Width: 80, Height: 24})
	if len(rs) != 2 || note == "" {
		t.Fatalf("fallback = %v %q", rs, note)
	}
}
