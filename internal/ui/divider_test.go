package ui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/layout"
)

// Issue #13: drag a divider with the mouse, and the resize keys that said
// "not supported" until a Manager could move a divider.

// twoColumns is a 100x31 view of panes a | b, split down the middle, from a
// Manager that sends its tree and can set a ratio.
func twoColumns(t *testing.T) (*fakeManager, *paneView) {
	t.Helper()
	m := newFakeManager(t, 2, 100, 31)
	m.sendLayout = true
	pv := openPlainView(t, m, 100, 31)
	pv.render()
	return m, pv
}

func slotOf(t *testing.T, pv *paneView, id string) paneSlot {
	t.Helper()
	for _, s := range pv.slots {
		if string(s.id) == id {
			return s
		}
	}
	t.Fatalf("no slot for pane %s", id)
	return paneSlot{}
}

func TestDraggingADividerMovesTheSplitAndResizesOnce(t *testing.T) {
	m, pv := twoColumns(t)
	a := slotOf(t, pv, "a")
	border := a.outer.X + a.outer.Width - 1 // a's right edge: the divider
	y := a.outer.Y + a.outer.Height/2

	if _, cmd := pv.mouse(tea.MouseClickMsg{X: border, Y: y, Button: tea.MouseLeft}); cmd != nil {
		t.Fatal("pressing a divider asked the Manager for something")
	}
	if pv.drag == nil {
		t.Fatal("a press on the divider did not start a drag")
	}
	for x := border + 1; x <= border+12; x++ {
		if _, cmd := pv.mouse(tea.MouseMotionMsg{X: x, Y: y, Button: tea.MouseLeft}); cmd != nil {
			t.Fatal("a motion event resized the panes; that waits for the release")
		}
	}
	pv.render()
	if got := slotOf(t, pv, "a").outer.Width; got != a.outer.Width+12 {
		t.Fatalf("while dragging, pane a is %d wide; want %d", got, a.outer.Width+12)
	}
	if len(m.ratios) != 0 {
		t.Fatalf("the Manager was told %d times before the release", len(m.ratios))
	}

	_, cmd := pv.mouse(tea.MouseReleaseMsg{X: border + 12, Y: y, Button: tea.MouseLeft})
	runCmd(t, cmd)
	if len(m.ratios) != 1 {
		t.Fatalf("release sent %d ratios; want exactly 1", len(m.ratios))
	}
	if r := m.ratios[0].ratio; !(r > 0.5 && r < 1) {
		t.Fatalf("ratio %v after dragging right; want more than half", r)
	}
	pv.sync(context.Background())
	pv.render()
	if got := slotOf(t, pv, "a").outer.Width; got != a.outer.Width+12 {
		t.Fatalf("after the Manager answered, pane a is %d wide; want %d", got, a.outer.Width+12)
	}
}

func TestAClickOnADividerWithoutMovingSendsNothing(t *testing.T) {
	m, pv := twoColumns(t)
	a := slotOf(t, pv, "a")
	x, y := a.outer.X+a.outer.Width-1, a.outer.Y+3
	pv.mouse(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	_, cmd := pv.mouse(tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft})
	runCmd(t, cmd)
	if len(m.ratios) != 0 || pv.drag != nil {
		t.Fatalf("a click sent %v and left drag=%v", m.ratios, pv.drag)
	}
}

func TestAPressInsideAPaneIsNotADrag(t *testing.T) {
	_, pv := twoColumns(t)
	b := slotOf(t, pv, "b")
	pv.mouse(tea.MouseClickMsg{X: b.content.X + 3, Y: b.content.Y + 3, Button: tea.MouseLeft})
	if pv.drag != nil {
		t.Fatal("a click in pane content started a drag")
	}
}

func TestResizeKeysMoveTheDivider(t *testing.T) {
	m, pv := twoColumns(t)
	before := slotOf(t, pv, "a").outer.Width
	// Focus is on a; ctrl+right in command mode moves a's right border right.
	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("ctrl+right"))
	runCmd(t, cmd)
	if len(m.ratios) != 1 {
		t.Fatalf("ctrl+right sent %d ratios; want 1 (status %q)", len(m.ratios), pv.status)
	}
	pv.sync(context.Background())
	pv.render()
	if got := slotOf(t, pv, "a").outer.Width; got != before+keyStep(layout.Right) {
		t.Fatalf("pane a is %d wide after ctrl+right; want %d", got, before+keyStep(layout.Right))
	}
	// ctrl+left from a: a has no left border, so its right border comes back.
	_, cmd = pv.key(keyPress("ctrl+left"))
	runCmd(t, cmd)
	pv.sync(context.Background())
	pv.render()
	if got := slotOf(t, pv, "a").outer.Width; got != before {
		t.Fatalf("pane a is %d wide after ctrl+left; want %d back", got, before)
	}
}

func TestResizeKeysSayWhyWhenTheyCannot(t *testing.T) {
	// A Manager with no tree: a daemon older than Info.Layout.
	m := newFakeManager(t, 2, 100, 31)
	pv := openPlainView(t, m, 100, 31)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("ctrl+right"))
	runCmd(t, cmd)
	if len(m.ratios) != 0 || !strings.Contains(pv.status, "restart") {
		t.Fatalf("old daemon: sent %v, status %q", m.ratios, pv.status)
	}

	// Up from a pane with nothing above or below it.
	m2, pv2 := twoColumns(t)
	pv2.key(keyPress(input.DefaultPrefix))
	_, cmd = pv2.key(keyPress("ctrl+up"))
	runCmd(t, cmd)
	if len(m2.ratios) != 0 || !strings.Contains(pv2.status, "no divider") {
		t.Fatalf("no divider: sent %v, status %q", m2.ratios, pv2.status)
	}
}

func TestDividerAtPicksTheInnermostSplit(t *testing.T) {
	m := newFakeManager(t, 3, 100, 31)
	m.sendLayout = true
	tr := rearrange(t, m) // a | (b over c)
	outer := (&paneView{w: 100, h: 31}).outer()
	g := tr.Geometry(outer)
	b := g["b"]
	split, o, ok := dividerAt(tr, outer, b.X+5, b.Y+b.Height-1)
	if !ok || o != layout.Rows {
		t.Fatalf("the b/c divider was not found: %q %v %v", split, o, ok)
	}
	if split == tr.Root() {
		t.Fatal("picked the outer split for a point on the inner divider")
	}
}
