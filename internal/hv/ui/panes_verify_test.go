package ui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/hv/input"
	"github.com/Dukotah/hv/internal/hv/layout"
	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/session"
)

// This file is the verification pass over the pane view, and its subject is the
// path the product actually runs on.
//
// session.Mux implements NEITHER PaneGeometry nor PaneLayout, so every real hv
// session renders through provisionalRects. fakeManager does implement
// PaneGeometry, which means the whole existing suite exercises the path no user
// has. plainManager below closes that gap.

// plainManager is a Manager with no geometry to offer: session.Mux as it is
// today.
//
// Geometry is shadowed with a DIFFERENT signature rather than omitted, because a
// promoted method cannot be removed by embedding and the point of the type is to
// fail PaneGeometry's type assertion the way Mux fails it. Nothing calls this
// method; its existence is the whole implementation.
type plainManager struct{ *fakeManager }

func (plainManager) Geometry() {}

// openPlainView is openView over a Manager that reports no geometry.
func openPlainView(t *testing.T, m *fakeManager, w, h int) *paneView {
	t.Helper()
	pv := newPaneView(plainManager{m}, "test")
	pv.open(m.id)
	pv.setSize(w, h)
	pv.sync(context.Background())
	return pv
}

func TestTheProvisionalPathIsTheOneRealSessionsUse(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openPlainView(t, m, 80, 25)
	if _, ok := pv.mgr.(PaneGeometry); ok {
		t.Fatal("plainManager satisfies PaneGeometry, so it does not model Mux")
	}
	if _, ok := pv.mgr.(PaneLayout); ok {
		t.Fatal("plainManager satisfies PaneLayout, so it does not model Mux")
	}
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "provisional") {
		t.Fatalf("a guessed layout did not say so, so the user cannot tell:\n%s", out)
	}
}

// TestZoomUnzoomsOnAManagerThatReportsNoGeometry is the defect the previous
// agent filed as unverified and left in the code.
//
// zoomState infers zoom from "one visible slot out of several panes". On the
// provisional path that state is unreachable: provisionalRects gives every pane
// in Info.Panes a rectangle whether the Manager zoomed one or not, so the slot
// count never changes and the inference always answers "not zoomed". Every
// prefix-z therefore sends zoom=true.
//
// Since Mux reports no geometry, that is not an edge case, it is the shipped
// behaviour: prefix-z is a one-way door. The user zooms a pane, presses the same
// key to get their other panes back, and nothing happens — with the key still
// listed in help and the status bar reporting success.
func TestZoomUnzoomsOnAManagerThatReportsNoGeometry(t *testing.T) {
	m := newFakeManager(t, 3, 80, 25)
	pv := openPlainView(t, m, 80, 25)
	pv.render()

	press := func() {
		t.Helper()
		pv.key(keyPress(input.DefaultPrefix))
		_, cmd := pv.key(keyPress("z"))
		runCmd(t, cmd)
		pv.sync(context.Background())
		pv.render()
	}
	press()
	press()

	if len(m.zooms) != 2 {
		t.Fatalf("zoom was reported %d times, want 2: %+v", len(m.zooms), m.zooms)
	}
	if m.zooms[0] != true || m.zooms[1] != false {
		t.Fatalf("zoom was reported as %+v, want [true false]: prefix-z cannot unzoom", m.zooms)
	}
}

// TestZoomKeepsToggledAfterAThirdAndFourthPress: a toggle that is remembered
// rather than observed has to stay in step over more than one round trip, or the
// key works once and then inverts.
func TestZoomKeepsToggledAfterAThirdAndFourthPress(t *testing.T) {
	m := newFakeManager(t, 3, 80, 25)
	pv := openPlainView(t, m, 80, 25)
	pv.render()
	for i := 0; i < 4; i++ {
		pv.key(keyPress(input.DefaultPrefix))
		_, cmd := pv.key(keyPress("z"))
		runCmd(t, cmd)
		pv.sync(context.Background())
		pv.render()
	}
	want := []bool{true, false, true, false}
	if len(m.zooms) != len(want) {
		t.Fatalf("got %+v, want %+v", m.zooms, want)
	}
	for i, w := range want {
		if m.zooms[i] != w {
			t.Fatalf("press %d reported %v, want %v (%+v)", i+1, m.zooms[i], w, m.zooms)
		}
	}
}

// TestGeometryStillOverridesARememberedZoom: the remembered intent is a
// fallback, not a second source of truth. When the Manager DOES report geometry,
// what is on screen wins — otherwise a zoom performed by another client (or
// undone by one) leaves this view's key inverted.
func TestGeometryStillOverridesARememberedZoom(t *testing.T) {
	m := newFakeManager(t, 3, 80, 25)
	pv := openView(t, m, 80, 25) // real geometry
	pv.render()

	// Another client zooms a pane; this view never pressed the key.
	if err := m.Zoom(context.Background(), m.id, m.panes[0].ID, true); err != nil {
		t.Fatal(err)
	}
	pv.sync(context.Background())
	pv.render()
	if len(pv.slots) != 1 {
		t.Fatalf("the other client's zoom is not on screen (%d slots)", len(pv.slots))
	}

	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("z"))
	runCmd(t, cmd)
	if got := m.zooms[len(m.zooms)-1]; got != false {
		t.Fatalf("prefix-z on a visibly zoomed pane sent zoom=%v, want false", got)
	}
}

// TestAFailedActionsMessageDoesNotFollowTheUserAround is the other item the
// previous agent filed as unverified and left in the code.
//
// A failed action writes "close failed: ..." into the status bar, and nothing on
// the passthrough path ever clears it. The user reads a stale failure while
// typing into a healthy agent, and the one line that tells them where their
// keystrokes are going is occupied by a lie about an action they have moved on
// from.
//
// It goes through model.Update rather than setting the field, because that is
// the only way a user reaches this state.
func TestAFailedActionsMessageDoesNotFollowTheUserAround(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	mod := paneModel(t, m, 80, 25)
	pv := mod.panes

	mod.Update(paneMsg{Verb: "close", Err: errors.New("pane is busy")})
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "close failed") {
		t.Fatalf("a failed close said nothing, so the test proves nothing:\n%s", out)
	}

	// One ordinary keystroke into the agent. The user has moved on.
	pv.key(keyPress("a"))
	out := ansi.Strip(pv.render())
	if strings.Contains(out, "close failed") {
		t.Fatalf("the stale failure is still in the status bar after a keystroke:\n%s",
			lastLine(out))
	}
}

// failKeySend is a backend whose pty is gone: the grid still reads, the write
// fails. pane.Fake has no knob for this and pane/ is another lane, so the
// failure is injected here.
type failKeySend struct{ *pane.Fake }

func (failKeySend) SendKey(pane.KeyEvent) error {
	return errors.New("write /dev/ptmx: file already closed")
}

// TestAKeystrokeThatCannotReachTheAgentSaysSo protects the failure mode this
// lane's whole status bar exists for, and it is the one a clear-on-keystroke fix
// can destroy.
//
// When the pty write fails the agent is unreachable: the user types and nothing
// moves, exactly as in the cropped-pane defect, except that here hv knows why.
// The only place it can say so is pv.status. So the stale-message clear has to
// run BEFORE the dispatcher, not after — clearing afterwards wipes the message
// the keystroke just produced and restores the silent-dead-terminal symptom
// with none of the cause.
func TestAKeystrokeThatCannotReachTheAgentSaysSo(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	first := m.panes[0].ID
	m.backends[first] = failKeySend{m.fake(first)}
	pv := openView(t, m, 80, 25)
	pv.render()
	if pv.focused() != first {
		t.Fatalf("focus is on %s, not the broken pane", pv.focused())
	}

	pv.key(keyPress("a"))
	if pv.status == "" {
		t.Fatal("a key that never reached the agent reported nothing at all")
	}
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "send key") {
		t.Fatalf("the failure is not in the status bar: %s", lastLine(out))
	}

	// Still true on the next keystroke: the user keeps typing into a dead pane
	// and must keep being told, not told once and then left in silence.
	pv.key(keyPress("b"))
	if pv.status == "" {
		t.Fatal("the second failed keystroke reported nothing")
	}
}

// TestAQuietPaneStillCostsNoFrameAfterTheStatusFix: clearing the status on every
// keystroke would mark the buffer dirty on every keystroke and undo the caching
// screen.go exists for. Only a change may dirty it.
func TestAQuietPaneStillCostsNoFrameAfterTheStatusFix(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	pv.scr.resetWrites()
	for i := 0; i < 5; i++ {
		pv.key(keyPress("a"))
	}
	if pv.scr.dirty {
		t.Fatal("five passthrough keys with no status to clear marked the buffer dirty")
	}
	if n := pv.scr.resetWrites(); n != 0 {
		t.Fatalf("five passthrough keys cost %d cell writes, want 0", n)
	}
}

// ------------------------------------------------- frame width, where it was not looked

// TestEveryFrameIsExactlyTheViewportOnTheProvisionalPath repeats the existing
// exact-frame sweep over the Manager real sessions have. The rectangles come
// from a different tree there, so the row arithmetic is a different arithmetic.
func TestEveryFrameIsExactlyTheViewportOnTheProvisionalPath(t *testing.T) {
	for _, n := range []int{2, 3, 5, 8} {
		for _, wh := range [][2]int{{80, 25}, {81, 24}, {37, 13}, {17, 7}, {3, 2}, {1, 1}} {
			w, h := wh[0], wh[1]
			m := newFakeManager(t, n, 80, 25)
			pv := openPlainView(t, m, w, h)
			rows := screenLines(pv.render())
			if len(rows) != h {
				t.Fatalf("%d panes at %dx%d: frame is %d rows", n, w, h, len(rows))
			}
			for i, l := range rows {
				if got := ansi.StringWidth(l); got != w {
					t.Fatalf("%d panes at %dx%d: row %d is %d cells: %q", n, w, h, i, got, l)
				}
			}
		}
	}
}

// TestTheHelpOverlayIsExactlyTheViewport: the exact-frame sweep renders the pane
// view, never the `?` overlay, which is a different renderer (renderHelp, not
// screen.frame) and the one the user is looking at when they are lost.
func TestTheHelpOverlayIsExactlyTheViewport(t *testing.T) {
	for _, wh := range [][2]int{{80, 25}, {40, 8}, {20, 40}, {12, 3}, {1, 1}} {
		w, h := wh[0], wh[1]
		m := newFakeManager(t, 2, 80, 25)
		pv := openView(t, m, w, h)
		pv.key(keyPress(input.DefaultPrefix))
		pv.key(keyPress("?"))
		if !pv.help {
			t.Fatal("prefix-? did not open the help overlay")
		}
		rows := screenLines(pv.render())
		if len(rows) != h {
			t.Fatalf("help at %dx%d is %d rows, want %d", w, h, len(rows), h)
		}
		for i, l := range rows {
			if got := ansi.StringWidth(l); got > w {
				t.Fatalf("help at %dx%d: row %d is %d cells, wider than the viewport: %q",
					w, h, i, got, l)
			}
		}
	}
}

// TestALongManagerErrorNeverWidensTheStatusRow: the status row is built by
// string arithmetic over a budget, and the inputs that stress it are a long
// manager error and a narrow terminal — which is exactly the pair that happens
// when a session dies on a split window. A status row one cell too wide wraps
// and pushes the whole frame up.
func TestALongManagerErrorNeverWidensTheStatusRow(t *testing.T) {
	long := strings.Repeat("manager is unreachable ", 20)
	for _, w := range []int{1, 2, 5, 13, 24, 37, 80, 200} {
		m := newFakeManager(t, 2, 80, 25)
		pv := openView(t, m, w, 10)
		pv.err = errors.New(long)
		pv.status = long
		pv.note = long
		rows := screenLines(pv.render())
		if len(rows) != 10 {
			t.Fatalf("w=%d: frame is %d rows", w, len(rows))
		}
		if got := ansi.StringWidth(rows[len(rows)-1]); got != w {
			t.Fatalf("w=%d: status row is %d cells, want %d: %q",
				w, got, w, rows[len(rows)-1])
		}
	}
}

// TestAWideClusterInAStatusMessageNeverWidensTheStatusRow: a pane title or a
// path in an error can be CJK, and the status row measures in cells. Truncating
// a 2-cell cluster to a 1-cell budget must drop it, not half-emit it.
func TestAWideClusterInAStatusMessageNeverWidensTheStatusRow(t *testing.T) {
	for _, w := range []int{1, 2, 3, 7, 16, 41, 80} {
		m := newFakeManager(t, 2, 80, 25)
		pv := openView(t, m, w, 6)
		pv.status = strings.Repeat("作業中", 30)
		rows := screenLines(pv.render())
		if got := ansi.StringWidth(rows[len(rows)-1]); got != w {
			t.Fatalf("w=%d: status row is %d cells, want %d: %q",
				w, got, w, rows[len(rows)-1])
		}
	}
}

// ------------------------------------------------- helpers

// paneModel is a Console sitting in the pane view, for the paths that only exist
// on model.Update (paneMsg, PasteMsg).
func paneModel(t *testing.T, m *fakeManager, w, h int) *model {
	t.Helper()
	mod := newModel(Options{Manager: m, Client: "test"})
	mod.width, mod.height = w, h
	mod.enterPanes(m.id)
	mod.panes.setSize(w, h)
	mod.panes.sync(context.Background())
	mod.panes.render()
	return mod
}

func lastLine(s string) string {
	ls := strings.Split(s, "\n")
	return ls[len(ls)-1]
}

var (
	_ session.Manager = plainManager{}
	_                 = layout.Columns
	_                 = pane.Region{}
)
