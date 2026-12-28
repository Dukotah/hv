package ui

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// The pane view: the half of the Console that makes hv a multiplexer rather than
// an observer. Phase 2e, roadmap item 2b/2d.
//
// It is a MODE of the existing Console, not a second program. The Inbox is
// untouched: `enter` on a session hv owns opens this view, `enter` on one hv
// does not own still hands the terminal over through tea.Exec exactly as Phase 1
// did (model.activate). Nothing in this file runs when m.mode != modePanes.
//
// Three rules shape everything here, and all three come from
// internal/session's package doc:
//
//  1. A pane OUTLIVES this view. Leaving the pane view detaches; it never kills
//     anything. The only calls here that end a pane are the explicit close and
//     kill actions.
//  2. Paint from the BACKEND, not from the protocol. session.Manager.Backend
//     exists so an in-process renderer can read the grid directly; a remote
//     client would use Snapshot plus EventPaneOutput instead.
//  3. Never recompute geometry. The rectangles come from internal/layout,
//     which guarantees an exact tiling; this file hit-tests and clips them and
//     does no rectangle arithmetic of its own.
//
// And one rule from internal/input: an agent pane gets FULL PASSTHROUGH.
// Every key except the prefix goes to the agent, ctrl+c included. That is why
// Update routes a key press to paneKey BEFORE the Console's own keymap: a single
// `q` reaching mapKey while a pane is focused would quit hv out from under the
// agent.

// PaneGeometry is the pane view's one ask of a session.Manager beyond the
// published interface: where each pane is.
//
// session.PaneInfo.Geometry is a layout.Info, which is layout's STRUCTURAL view
// (id, parent, orientation, ratio, children) and carries no rectangle; and
// Info.Panes lists only leaves, so the split nodes' orientations and ratios are
// not reachable from it either. A renderer cannot place panes from that, and it
// may not invent the arithmetic — layout owns the exact-tiling guarantee.
//
// So a Manager MAY implement one of these two optional interfaces, which the
// pane view type-asserts in order, and which are the only supported way to get
// a faithful layout on screen:
//
//	PaneGeometry — hand back layout.Tree.Geometry(outer) for the session.
//	PaneLayout   — hand back the tree itself; the view calls Geometry on it.
//
// A Manager that implements neither still renders: see provisionalRects. It is
// labelled as provisional in the status bar, because a layout the user arranged
// and a layout hv guessed must not look identical.
type PaneGeometry interface {
	Geometry(id session.ID, outer pane.Region) (map[session.PaneID]pane.Region, error)
}

// PaneLayout is the second accepted shape of the geometry ask. See PaneGeometry.
type PaneLayout interface {
	LayoutTree(id session.ID) (*layout.Tree, error)
}

// paneSlot is one pane as the renderer sees it: where it is, what is behind it,
// and what the Manager last said about it.
type paneSlot struct {
	id      session.PaneID
	sid     session.ID  // the session this pane belongs to
	caption string      // grid: the agent's name, shown instead of the pane title
	name    string      // the session's name, which the border label leads with
	outer   pane.Region // including the border
	content pane.Region // inside the border: where cells go
	be      pane.PaneBackend
	info    session.PaneInfo

	// cols, rows is the backend's grid size when the slot table was built.
	//
	// It is here to be COMPARED, not to be painted from. A backend can shrink
	// under the view (the smallest-attached-viewport rule), and the cells
	// outside its new grid are no longer addressable, so no damage region can
	// ever cover them again. Without noticing the size change here, the text
	// from the old larger grid stays painted inside the pane's border for the
	// rest of the session.
	cols, rows int
}

// paneView is the pane-view state. It hangs off model as one field, so the
// Inbox's state is physically separate and cannot be disturbed by anything here.
type paneView struct {
	harnessForPID func(int) string // current fleet detection, if available
	mgr           session.Manager
	client        string

	sid  session.ID
	info session.Info // last good; never cleared on a Manager error
	err  error        // last Manager error, shown in the status bar

	scr    *screen
	w, h   int
	slots  []paneSlot
	cur    cursorOverlay
	full   bool // next repaint repaints everything
	primed bool // info has been fetched at least once

	// lastBody, lastStatus and lastFrame are render's previous inputs and
	// result, so an idle frame returns the string it already built.
	lastBody, lastStatus, lastFrame string

	disp   *input.Dispatcher
	keymap *input.Keymap
	// dispFor is the pane the dispatcher's target is currently bound to, so
	// focus moving rebinds it rather than sending keys to the old pane.
	dispFor session.PaneID

	help bool
	// tabs is the agent strip on the status row, and hits where each was drawn.
	tabs []paneTab
	hits []tabHit
	// copy is the scrollback view, non-nil exactly while copy mode is open.
	copy *scrollView
	// ws is the workspace picker submode, non-nil while open (workspace.go).
	ws     *workspacePicker
	status string
	note   string // sticky layout provenance note ("provisional layout")

	// sentSize is the viewport this view last reported with resizeCmd, so a
	// change of shape (split, close, zoom) can be told to the Manager.
	sentSize [2]int

	// drag is a divider being dragged with the mouse (divider.go), nil
	// otherwise. While it is set the view paints from its private tree.
	drag *dividerDrag

	// watch turns session events into "this pane has output" (wake.go), so a
	// frame asks only those panes for Damage. Nil without a Manager.
	watch *paneWatch

	// The grid: every agent on one screen. See grid.go.
	grid       bool
	gridList   []session.Info // every session, in tab order
	gridHidden int            // agents that did not fit
	gridSig    string         // the tile sizes last reported to the Manager

	// The overseer panel (overseer.go) is a second paneView drawn in a float
	// over the Inbox. float marks it: it refuses the actions that would turn
	// the overseer's session into something else (a split, the grid, another
	// agent) and its `?` lists the panel's own keys. caption, when set,
	// replaces the border label; blurred draws the border light and hides the
	// cursor, because the keyboard is on the Inbox.
	float   bool
	caption string
	blurred bool
}

func newPaneView(mgr session.Manager, client string) *paneView {
	if client == "" {
		client = "console"
	}
	km := input.MustDefaultKeymap()
	pv := &paneView{
		mgr:    mgr,
		client: client,
		keymap: km,
		disp:   input.NewDispatcher(km, nil),
		scr:    newScreen(0, 0),
		full:   true,
	}
	if mgr != nil {
		pv.watch = newPaneWatch()
	}
	return pv
}

// watchVisible subscribes the watch to exactly the sessions on screen.
func (pv *paneView) watchVisible() {
	if pv.watch == nil {
		return
	}
	if pv.grid {
		ids := make([]session.ID, 0, len(pv.gridList))
		for _, in := range pv.gridList {
			ids = append(ids, in.ID)
		}
		pv.watch.watch(pv.mgr, ids)
		return
	}
	if pv.sid != "" {
		pv.watch.watch(pv.mgr, []session.ID{pv.sid})
	}
}

// open points the view at a session and forces a full repaint.
func (pv *paneView) open(id session.ID) {
	if pv.grid {
		// The slot table is the grid's tiles, and its ids are not pane ids.
		pv.grid = false
		pv.gridSig = ""
		pv.slots = nil
		pv.dispFor = ""
		pv.copy = nil
		pv.ws = nil
		pv.status = ""
		pv.disp.SetMode(input.ModePassthrough)
	}
	if pv.sid != id {
		pv.info = session.Info{}
		pv.primed = false
		pv.dispFor = ""
		pv.disp.SetMode(input.ModePassthrough)
		// The slot table carries the OLD session's backends, and bindTarget
		// reads it: a key pressed between here and the first paint would be
		// written into a pane of the session the user just left. The error,
		// status and layout note belong to that session too, and a stale
		// "cannot read session" on the new one's first frame is a lie.
		pv.slots = nil
		pv.err = nil
		pv.status = ""
		pv.note = ""
		pv.copy = nil
		pv.ws = nil
		pv.drag = nil
	}
	pv.sid = id
	pv.help = false
	pv.ws = nil
	pv.full = true
}

// mode reports the input mode, for the status bar. A user in command mode must
// be able to see that their next keystroke is not going to the agent.
func (pv *paneView) mode() input.Mode { return pv.disp.Mode() }

// focused is the pane the keyboard belongs to.
//
// It is the Manager's Focused when that pane is actually on screen, and the
// first visible pane otherwise. The fallback is not cosmetic: Info.Focused can
// name a pane the view has no rectangle for — one that exited and was reaped
// between two syncs, or one hidden behind a zoom — and without the fallback
// every input path resolved to a nil backend. That is a terminal that silently
// swallows every keystroke, with no cursor and no heavy border to explain it;
// the only escape was guessing at a digit jump.
//
// Border, cursor and input all read this one function, so what takes the keys
// is always the pane drawn as focused.
func (pv *paneView) focused() session.PaneID {
	if pv.grid {
		want := gridSlotID(pv.sid)
		for _, s := range pv.slots {
			if s.id == want {
				return want
			}
		}
		if len(pv.slots) > 0 {
			return pv.slots[0].id
		}
		return ""
	}
	if id := pv.info.Focused; id != "" {
		for _, s := range pv.slots {
			if s.id == id {
				return id
			}
		}
	}
	if len(pv.slots) > 0 {
		return pv.slots[0].id
	}
	// A workspace switch clears the slots. Help can ask for the target
	// before the next paint, while tree focus is hidden behind a zoom.
	if pv.info.Zoomed != "" {
		for _, pane := range pv.info.Panes {
			if pane.ID == pv.info.Zoomed {
				return pane.ID
			}
		}
	}
	return pv.info.Focused
}

// slot returns the slot for a pane id.
func (pv *paneView) slot(id session.PaneID) (paneSlot, bool) {
	for _, s := range pv.slots {
		if s.id == id {
			return s, true
		}
	}
	return paneSlot{}, false
}

// backend is the focused pane's backend, or nil. Every input path goes through
// it: hv never writes keystrokes, mouse reports or pastes with Manager.Write,
// because that bypasses the backend's bracketed-paste sanitiser and re-opens the
// prompt injection internal/pane documents.
func (pv *paneView) backend() pane.PaneBackend {
	s, ok := pv.slot(pv.focused())
	if !ok {
		return nil
	}
	return s.be
}

// ---------------------------------------------------------------- sizing

// setSize records a new viewport. It does NOT assume the new size won: the
// Manager applies the smallest-attached-viewport rule across every attached
// client, and the geometry the view then paints from is whatever that produced.
func (pv *paneView) setSize(w, h int) {
	if w == pv.w && h == pv.h {
		return
	}
	pv.w, pv.h = w, h
	pv.scr.resize(w, h)
	pv.full = true
}

// reportSize tells the Manager this client's viewport. Called from a tea.Cmd, so
// a slow Manager cannot stall a frame.
//
// It takes the size rather than reading pv, because it runs on the Cmd's
// goroutine and the fields the size is derived from are the render path's. The
// caller computes it with [paneView.drawSize] first, on the Update goroutine.
func (pv *paneView) reportSize(ctx context.Context, w, h int) error {
	if pv.mgr == nil || pv.sid == "" || w < 1 || h < 1 {
		return nil
	}
	return pv.mgr.Resize(ctx, pv.sid, pv.client, w, h)
}

// drawSize is the viewport to REPORT for a terminal of w x h: the area the view
// actually paints pane cells into.
//
// The raw terminal size is the wrong number and the error is not cosmetic. A
// Manager tiles the viewport a client reports and resizes each PTY to the
// rectangle that falls out (session.Mux.applyGeometryLocked), while this view
// keeps the last row for the status line and then paints cells only INSIDE each
// pane's border. Report the raw size and the agent is told it has rows and
// columns that are nowhere on screen; for Claude Code those are the bottom of
// its input box and the column its cursor sits in, so the user types and sees
// nothing move.
//
// So: subtract the status row, then subtract the border ring once per pane the
// chrome crosses on each axis. The count comes from the slot table's distinct
// origins, which is the number of panes crossed left-to-right and top-to-bottom.
// For the common single-pane case that is exact. For a grid it can over-subtract
// when the Manager's tree differs from the one the view was given, and that
// direction is deliberate: a pane smaller than its rectangle leaves a blank
// margin, while a pane larger than its rectangle has its edge silently cropped.
// Blank is recoverable, cropped is invisible.
func (pv *paneView) drawSize(w, h int) (int, int) {
	o := pane.Region{Width: w, Height: h - 1}
	if o.Height < 1 {
		o.Height = 1
	}
	if len(pv.slots) == 0 && pv.primed {
		// Reported before the first paint, which is the normal case on attach:
		// build the table rather than guess. buildSlots is idempotent.
		pv.buildSlots()
	}
	across, down := 1, 1
	if len(pv.slots) > 0 {
		xs, ys := map[int]bool{}, map[int]bool{}
		for _, s := range pv.slots {
			xs[s.outer.X] = true
			ys[s.outer.Y] = true
		}
		across, down = len(xs), len(ys)
	}
	return max(1, o.Width-chrome(across)), max(1, o.Height-chrome(down))
}

// chrome is how many cells of one axis hv's own frames cost for a layout that
// is n panes deep along it: two per frame, plus one per interior split boundary.
//
// The extra cell per boundary is the rounding slack. A smaller container does
// not divide into the same shares as a larger one — layout splits by ratio and
// rounds, so a share can come out one cell wider than the share of the bigger
// container it is derived from — and a share one cell wider than the rectangle
// the view paints is a column of the agent's screen that is never visible.
// Spending (n-1) cells makes the arithmetic one-sided in the safe direction.
func chrome(n int) int {
	if n < 1 {
		n = 1
	}
	return 2*n + n - 1
}

// outer is the rectangle the layout tiles: the viewport minus the status line.
func (pv *paneView) outer() pane.Region {
	h := pv.h - 1
	if h < 0 {
		h = 0
	}
	return pane.Region{Width: pv.w, Height: h}
}

// ---------------------------------------------------------------- geometry

// rects asks for the pane rectangles, preferring whatever the Manager can tell
// us and degrading to a provisional tiling rather than to a blank screen.
func (pv *paneView) rects(info session.Info, outer pane.Region) (map[session.PaneID]pane.Region, string) {
	if pv.drag != nil {
		return pv.drag.tree.Geometry(outer), ""
	}
	if pv.mgr != nil {
		if g, ok := pv.mgr.(PaneGeometry); ok {
			if rs, err := g.Geometry(pv.sid, outer); err == nil && len(rs) > 0 {
				return rs, ""
			} else if err != nil {
				return provisionalRects(info, outer), "layout: " + err.Error()
			}
		}
		if l, ok := pv.mgr.(PaneLayout); ok {
			if t, err := l.LayoutTree(pv.sid); err == nil && t != nil && !t.Empty() {
				return t.Geometry(outer), ""
			} else if err != nil {
				return provisionalRects(info, outer), "layout: " + err.Error()
			}
		}
	}
	if t := treeOf(info); t != nil {
		return t.Geometry(outer), ""
	}
	if len(info.Panes) <= 1 {
		// One pane is the whole container under every tiling, so there is
		// nothing provisional about it.
		if len(info.Panes) == 1 {
			return map[session.PaneID]pane.Region{info.Panes[0].ID: outer}, ""
		}
		return nil, ""
	}
	return provisionalRects(info, outer), "provisional layout"
}

// treeOf decodes the layout tree the Manager sent with info (session.Info.Layout),
// or returns nil when there is none to trust.
//
// This is how a real session gets its real rectangles: the Mux encodes its
// active workspace's tree into Info, the daemon carries it, and the view asks
// the decoded tree for Geometry. The arithmetic is layout's, as rule 3 above
// requires; the view only chooses the container.
//
// A tree whose leaves are not exactly info's panes is refused rather than
// drawn. The two are read under one lock in the Mux, so a mismatch means
// something between here and there is wrong, and a layout with a pane missing
// or a stranger in it would put one agent's screen in another's rectangle.
func treeOf(info session.Info) *layout.Tree {
	if len(info.Layout) == 0 || len(info.Panes) == 0 {
		return nil
	}
	t, err := layout.DecodeTree(info.Layout, layout.DefaultConstraints)
	if err != nil || t.Empty() {
		return nil
	}
	leaves := t.Leaves()
	if len(leaves) != len(info.Panes) {
		return nil
	}
	want := make(map[session.PaneID]bool, len(info.Panes))
	for _, p := range info.Panes {
		want[p.ID] = true
	}
	for _, id := range leaves {
		if !want[id] {
			return nil
		}
	}
	return t
}

// provisionalRects is the fallback for a daemon older than session.Info.Layout,
// which reports the panes but not the tree: a real layout.Tree built from the
// pane list in the order the Manager gave it, split alternately, and asked for
// its geometry.
//
// The arithmetic is still layout's, so the result tiles the container exactly
// and no two panes overlap. What is provisional is the TREE, not the rectangles:
// the user's own splits and ratios are not recoverable from session.Info, so
// this is a guess at the arrangement and the status bar says so.
func provisionalRects(info session.Info, outer pane.Region) map[session.PaneID]pane.Region {
	ids := make([]session.PaneID, 0, len(info.Panes))
	for _, p := range info.Panes {
		if p.ID == info.Zoomed && p.ID != "" {
			return map[session.PaneID]pane.Region{p.ID: outer}
		}
		ids = append(ids, p.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	t, err := layout.New(ids[0], layout.DefaultConstraints)
	if err != nil {
		return nil
	}
	for i, id := range ids[1:] {
		o := layout.Columns
		if i%2 == 1 {
			o = layout.Rows
		}
		if err := t.Add(id, o); err != nil {
			break
		}
	}
	if info.Focused != "" {
		_ = t.SetFocus(info.Focused)
	}
	return t.Geometry(outer)
}

// borderInset splits an outer rectangle into its border box and its content.
//
// A pane narrower or shorter than 3 cells has no room for a box AND content, so
// it gets no border and all of its rectangle: losing the frame is better than
// losing the pane. The caller knows which happened by comparing the two rects.
func borderInset(outer pane.Region) pane.Region {
	if outer.Width < 3 || outer.Height < 3 {
		return outer
	}
	return pane.Region{X: outer.X + 1, Y: outer.Y + 1, Width: outer.Width - 2, Height: outer.Height - 2}
}

// ---------------------------------------------------------------- refresh

// sync pulls the Manager's view of the session. On error it keeps the last good
// Info — the same degrade rule the Inbox uses — and records the error for the
// status bar.
func (pv *paneView) sync(ctx context.Context) {
	if pv.mgr != nil && pv.grid {
		pv.syncGrid(ctx)
		pv.watchVisible()
		return
	}
	if pv.mgr == nil || pv.sid == "" {
		return
	}
	info, err := pv.managerGet(ctx)
	if err != nil {
		pv.err = err
		return
	}
	pv.err = nil
	info.Panes = info.ActivePanes()
	if !sameShape(pv.info, info) {
		pv.full = true
		pv.ws.followSelection(pv.info.Workspaces, info.Workspaces)
		// Help can stay open across a remote workspace switch or pane move.
		// Until the next paint, old slots would route focus to a hidden pane.
		panesChanged := !samePaneIDs(pv.info.Panes, info.Panes)
		// A remote move, close or focus change can replace the input target
		// without switching workspaces. A rename keeps the reader in scrollback.
		if active, _ := gridPane(info); active.ID != pv.focused() {
			pv.resetBeforeWorkspaceChange()
		}
		if pv.info.Workspace != info.Workspace || pv.info.Zoomed != info.Zoomed || panesChanged {
			pv.slots = nil
		}
	}
	pv.info = info
	pv.primed = true
	pv.watchVisible()
}

// managerGet and managerBackend are the two Manager calls this file makes that
// are NOT inside a tea.Cmd: sync runs on the Update path and buildSlots runs on
// the render path. That makes them the worst place in the package for a panic,
// because there is no Cmd goroutine to recover in — a Manager that panics in Get
// takes the process down from inside View() and the user loses their shell, not
// a frame. Every other Manager call here is wrapped by mgrCmd for the same
// reason; these two are wrapped here.
func (pv *paneView) managerGet(ctx context.Context) (info session.Info, err error) {
	defer func() {
		if r := recover(); r != nil {
			info, err = session.Info{}, fmt.Errorf("session unavailable: %v", r)
		}
	}()
	return pv.mgr.Get(ctx, pv.sid)
}

func (pv *paneView) managerBackend(id session.PaneID) pane.PaneBackend {
	return pv.backendOf(pv.sid, id)
}

func (pv *paneView) backendOf(sid session.ID, id session.PaneID) (be pane.PaneBackend) {
	defer func() {
		if r := recover(); r != nil {
			be = nil // paintMissing says so on screen; a blank pane would not
		}
	}()
	b, ok := pv.mgr.Backend(sid, id)
	if !ok {
		return nil
	}
	return b
}

func samePaneIDs(a, b []session.PaneInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

// sameShape reports whether two Infos would paint the same frame structure.
// Pane set, order, focus, exit state (its code included, because the code is
// half of what the caption says) and title all change a border or a
// rectangle, so any of them forces a full repaint — the title because it is the
// border's caption, and captions are only drawn on a full pass.
func sameShape(a, b session.Info) bool {
	if a.Focused != b.Focused || a.Zoomed != b.Zoomed || a.Workspace != b.Workspace ||
		len(a.Panes) != len(b.Panes) || !sameWorkspaces(a.Workspaces, b.Workspaces) ||
		!bytes.Equal(a.Layout, b.Layout) {
		return false
	}
	for i := range a.Panes {
		if a.Panes[i].ID != b.Panes[i].ID ||
			a.Panes[i].Exited != b.Panes[i].Exited ||
			a.Panes[i].ExitErr != b.Panes[i].ExitErr ||
			a.Panes[i].ExitCode != b.Panes[i].ExitCode ||
			a.Panes[i].Title != b.Panes[i].Title {
			return false
		}
	}
	return true
}

// buildSlots recomputes the slot table from the current Info and geometry. It
// returns false when there is nothing to paint.
func (pv *paneView) buildSlots() bool {
	if pv.grid {
		return pv.buildGridSlots()
	}
	outer := pv.outer()
	rs, note := pv.rects(pv.info, outer)
	pv.note = note

	slots := make([]paneSlot, 0, len(pv.info.Panes))
	for _, pi := range pv.info.Panes {
		r, ok := rs[pi.ID]
		if !ok {
			// Hidden behind a zoom, per layout.Tree.Geometry.
			continue
		}
		s := paneSlot{id: pi.ID, sid: pv.sid, name: pv.info.Name, caption: pv.caption, outer: r, content: borderInset(r), info: pi}
		if pv.mgr != nil {
			s.be = pv.managerBackend(pi.ID)
		}
		if s.be != nil {
			s.cols, s.rows = s.be.Size()
		}
		slots = append(slots, s)
	}
	// Reading order, so the digit jumps and focus-next agree with the screen.
	sort.SliceStable(slots, func(i, j int) bool {
		if slots[i].outer.Y != slots[j].outer.Y {
			return slots[i].outer.Y < slots[j].outer.Y
		}
		return slots[i].outer.X < slots[j].outer.X
	})
	if !sameSlots(pv.slots, slots) {
		pv.full = true
	}
	pv.slots = slots
	return len(slots) > 0
}

func sameSlots(a, b []paneSlot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].id != b[i].id || a[i].caption != b[i].caption || a[i].name != b[i].name || a[i].outer != b[i].outer || a[i].be != b[i].be ||
			a[i].cols != b[i].cols || a[i].rows != b[i].rows {
			return false
		}
	}
	return true
}

// repaint is the damage-driven paint pass.
//
// Full repaint happens on a resize, a geometry change, a focus change, a pane
// appearing or exiting, and the first frame. Otherwise each backend is asked for
// its damage and ONLY those cells are read and written. That is the difference
// between a multiplexer that feels instant at eight panes and one that does not:
// a quiet pane returns no regions, so it costs one Damage() call and nothing
// else. TestQuietPaneCostsNoCellWrites holds the line.
func (pv *paneView) repaint() {
	if pv.w < 1 || pv.h < 1 {
		return
	}
	if !pv.buildSlots() {
		pv.full = true
		pv.scr.clear()
		pv.paintCentred(pv.emptyLines())
		pv.syncCursor()
		return
	}
	if !pv.fits() {
		pv.full = true
		pv.scr.clear()
		pv.paintCentred(pv.tooSmallLines())
		return
	}

	full := pv.full
	pv.full = false
	if full {
		pv.scr.clear()
	}
	// Taken on every pass, full or not, so marks never pile up behind a run
	// of full repaints (which drain Damage themselves).
	frame := pv.watch.frame()
	for i := range pv.slots {
		s := &pv.slots[i]
		if full {
			pv.paintBorder(*s)
		}
		switch {
		case s.be == nil:
			if full {
				pv.paintMissing(*s)
			}
		case full:
			pv.drainDamage(s)
			pv.paintRegion(*s, pane.Region{Width: s.content.Width, Height: s.content.Height})
		case !frame.needs(s.sid, s.info.ID):
			// s.info.ID, not s.id: a grid tile's id names the tile, and the
			// output events name the pane inside it.
			// No output since the last frame: not even a Damage call.
		default:
			for _, d := range s.be.Damage() {
				pv.paintRegion(*s, d)
			}
		}
	}
	pv.syncCursor()
}

// fits reports whether the viewport can carry the layout at all. A pane with no
// content rectangle left means the terminal is too small, and the honest answer
// is to say so rather than to paint borders over each other.
func (pv *paneView) fits() bool {
	if pv.h < 4 || pv.w < 8 {
		return false
	}
	for _, s := range pv.slots {
		if s.content.Width < 1 || s.content.Height < 1 {
			return false
		}
		// borderInset drops the frame rather than the pane when a rectangle is
		// under 3 cells, and for ONE pane that is the right trade: the content
		// is still unambiguous without a box around it. With more than one it
		// is not. The frame is the only boundary between two panes and the only
		// carrier of which one has focus, so a frameless pane in a multi-pane
		// layout paints two blank rectangles the user cannot tell apart and
		// cannot find the keyboard in. Saying the terminal is too small is the
		// honest answer; it also names the key that zooms one pane to full size.
		if len(pv.slots) > 1 && s.content == s.outer {
			return false
		}
	}
	return true
}

// drainDamage throws away damage we are about to repaint wholesale, so the next
// frame is not told to repaint it again. Damage() is a drain, not a query.
func (pv *paneView) drainDamage(s *paneSlot) {
	if s.be != nil {
		s.be.Damage()
	}
}

// paintRegion copies one damaged rectangle of a pane's grid into the buffer.
//
// reg is in PANE-LOCAL coordinates, as [pane.Region] from a backend is. It is
// clipped to the content rectangle AND to the backend's own size: the Manager
// applies the smallest-attached-viewport rule, so a backend may legitimately be
// smaller than the rectangle layout gave it, and the slack is left blank rather
// than filled with out-of-bounds reads.
func (pv *paneView) paintRegion(s paneSlot, reg pane.Region) {
	if s.be == nil || reg.Empty() {
		return
	}
	cols, rows := s.be.Size()
	x0, y0 := reg.X, reg.Y
	// Grow one column left: a damage region may start on the continuation half
	// of a wide cluster, whose left half is outside it. Repainting from the
	// cluster's own column is the only way to put both halves back.
	if x0 > 0 {
		x0--
	}
	x1, y1 := reg.X+reg.Width, reg.Y+reg.Height
	if x1 > cols {
		x1 = cols
	}
	if y1 > rows {
		y1 = rows
	}
	if x1 > s.content.Width {
		x1 = s.content.Width
	}
	if y1 > s.content.Height {
		y1 = s.content.Height
	}
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			c, ok := s.be.Cell(x, y)
			if !ok {
				pv.scr.set(s.content.X+x, s.content.Y+y, scell{})
				continue
			}
			sx, sy := s.content.X+x, s.content.Y+y
			switch {
			case c.Width == 0:
				// Per [pane.Cell] a 0-width cell is "the right half of my left
				// neighbour" and MUST NOT be painted; marking it cont emits
				// nothing for it, because the wide cluster to its left already
				// occupies both columns. If the damage region began here, the
				// grow-left above covered the cluster itself.
				//
				// The left-neighbour check is defensive and cheap: pane.Fake
				// reports an untouched cell as a zero Cell, which is 0-width
				// with no content, and taking that for a continuation would
				// emit nothing for every blank cell and shift the whole row.
				if left, ok := s.be.Cell(x-1, y); x > 0 && ok && left.Width >= 2 {
					pv.scr.set(sx, sy, scell{st: c.Style, cont: true})
					continue
				}
				pv.scr.set(sx, sy, scell{st: c.Style})
			case c.Width >= 2:
				if x+1 >= s.content.Width || x+1 >= cols {
					// A wide cluster with nowhere to put its second half: a
					// space is the only honest thing, because emitting the
					// cluster would overflow the pane and shift the border.
					pv.scr.set(sx, sy, scell{st: c.Style})
					continue
				}
				pv.scr.set(sx, sy, scell{ch: c.Content, st: c.Style})
				pv.scr.set(sx+1, sy, scell{st: c.Style, cont: true})
			default:
				pv.scr.set(sx, sy, scell{ch: c.Content, st: c.Style})
			}
		}
	}
}

// syncCursor places the terminal cursor on the focused pane.
//
// The cursor is an overlay (see cursorOverlay), so moving it costs no cell
// writes — which matters because it moves on every keystroke, and a pane whose
// cursor is merely blinking is still a quiet pane.
func (pv *paneView) syncCursor() {
	next := cursorOverlay{}
	if s, ok := pv.slot(pv.focused()); ok && s.be != nil && !s.info.Exited && !pv.blurred {
		c := s.be.Cursor()
		if !c.Hidden && !c.OffScreen {
			x, y := s.content.X+c.X, s.content.Y+c.Y
			if x >= s.content.X && y >= s.content.Y &&
				x < s.content.X+s.content.Width && y < s.content.Y+s.content.Height {
				next = cursorOverlay{x: x, y: y, visible: true}
			}
		}
	}
	if next != pv.cur {
		pv.cur = next
		pv.scr.dirty = true
	}
}

// ---------------------------------------------------------------- borders

// paintBorder draws one pane's frame. The focused pane is the only one with a
// heavy box and a bright label, which is the whole point: at eight panes the
// user must know where their keystrokes are going without reading anything.
//
// Colour is never the only carrier (the Inbox's rule, view.go): the focused
// pane's box is drawn with HEAVY line glyphs and the others with light ones, so
// focus survives NO_COLOR and a 2-colour terminal.
func (pv *paneView) paintBorder(s paneSlot) {
	if s.content == s.outer {
		return // too small for a frame; the content got the whole rectangle
	}
	focused := s.id == pv.focused() && !pv.blurred
	g := lightBox
	st := pane.Style{Fg: pane.Indexed(8)}
	if focused {
		g = heavyBox
		st = pane.Style{Fg: pane.Indexed(12), Attrs: pane.AttrBold}
	}
	o := s.outer
	right, bottom := o.X+o.Width-1, o.Y+o.Height-1
	for x := o.X + 1; x < right; x++ {
		pv.scr.set(x, o.Y, scell{ch: g.h, st: st})
		pv.scr.set(x, bottom, scell{ch: g.h, st: st})
	}
	for y := o.Y + 1; y < bottom; y++ {
		pv.scr.set(o.X, y, scell{ch: g.v, st: st})
		pv.scr.set(right, y, scell{ch: g.v, st: st})
	}
	pv.scr.set(o.X, o.Y, scell{ch: g.tl, st: st})
	pv.scr.set(right, o.Y, scell{ch: g.tr, st: st})
	pv.scr.set(o.X, bottom, scell{ch: g.bl, st: st})
	pv.scr.set(right, bottom, scell{ch: g.br, st: st})

	label := paneLabel(s, focused)
	if label != "" && o.Width > 4 {
		pv.scr.writeText(o.X+2, o.Y, label, st, o.Width-4)
	}
}

type boxGlyphs struct{ h, v, tl, tr, bl, br string }

var (
	lightBox = boxGlyphs{"─", "│", "┌", "┐", "└", "┘"}
	heavyBox = boxGlyphs{"━", "┃", "┏", "┓", "┗", "┛"}
)

// paneLabel is the border caption: which agent this is, and — the part that
// must never be dropped — why it exited, if it did. See paneName for the first.
func paneLabel(s paneSlot, focused bool) string {
	parts := []string{}
	title := s.caption
	if title == "" {
		title = paneName(s)
	}
	parts = append(parts, title)
	if s.info.Exited {
		parts = append(parts, "EXITED: "+exitReason(s.info))
	}
	label := strings.Join(parts, " · ")
	if focused {
		return "▌ " + label + " "
	}
	return " " + label + " "
}

// exitReason and exitSummary are the only two places that decide what a dead
// pane's status MEANS on screen, and they differ only in how much room they have.
//
// The rules both enforce, in the order they are checked:
//
//   - A positive ExitCode wins, even over ExitErr, and this order is the whole
//     correctness of this pair. A real child that exits non-zero arrives with
//     BOTH fields set: internal/pane fills ExitCode from *exec.ExitError and
//     ExitErr from the same error's text, which for a status exit is the string
//     "exit status 3" — the same fact, in more cells, missing the word that says
//     it is a failure. Checking ExitErr first therefore made the status branch
//     unreachable for every crash a user will ever see, and put the one caption
//     that must read as a failure ("failed, exit 3") on only the synthetic case
//     where a code arrives without an error.
//   - ExitErr next, when there is no usable code. For a signalled pane it is the
//     ONLY place the reason exists (ExitCode is -1 and carries nothing), so
//     dropping it would turn "signal: killed" into "unknown". It also wins over
//     a 0 code, because an error string and an observed success contradict each
//     other and the safe reading of a contradiction is not "ok".
//   - 0 with no error is reserved by session.PaneInfo's doc for an observed
//     success, so it is the one case that reads as clean.
//   - A negative code is NOT a number the user may read as a status. -1 means
//     "nobody knows", and printing it would invite a bug report about a process
//     that exited "minus one".
//
// Clean and failed differ in a WORD, not a colour: the border caption is drawn
// in the pane's focus style and has no colour of its own, and colour is never
// the only carrier anywhere in this Console (view.go's rule).
//
// exitReason is the border caption's half, and it is terse because its budget is
// brutal: at two panes on an 80-column terminal the caption has about sixteen
// cells left after the pane's title, and "signal: killed" is fourteen of them.
// So a bare ExitErr is passed through with no prefix — it already reads as a
// death, and spending cells on one would truncate the reason it exists to carry.
func exitReason(pi session.PaneInfo) string {
	switch {
	case pi.ExitCode > 0:
		return fmt.Sprintf("failed, exit %d", pi.ExitCode)
	case pi.ExitErr != "":
		return pi.ExitErr
	case pi.ExitCode == 0:
		return "ok, exit 0"
	default:
		return "failed, unknown"
	}
}

// exitSummary is the same judgement said in full, for the places that have a
// whole line: the status bar and an exited pane's empty rectangle.
func exitSummary(pi session.PaneInfo) string {
	switch {
	case pi.ExitCode > 0:
		return fmt.Sprintf("failed: exit %d", pi.ExitCode)
	case pi.ExitErr != "":
		return "failed: " + pi.ExitErr
	case pi.ExitCode == 0:
		return "exited cleanly, exit 0"
	default:
		return "failed: exit status unknown"
	}
}

// paintMissing fills a pane whose backend the Manager could not hand us. It
// never leaves the rectangle blank: a blank pane reads as a working pane with
// nothing in it, which is the one thing it is not.
func (pv *paneView) paintMissing(s paneSlot) {
	why := "this pane cannot be drawn here"
	if s.info.Exited {
		why = exitSummary(s.info)
	}
	st := pane.Style{Fg: pane.Indexed(8), Attrs: pane.AttrFaint}
	y := s.content.Y + s.content.Height/2
	pv.scr.writeText(s.content.X, y, why, st, s.content.Width)
}

// ---------------------------------------------------------------- degrade

func (pv *paneView) emptyLines() []string {
	if pv.sid == "" {
		return []string{"no agent open", "pick one in the agent list: " + pv.prefixHint("w")}
	}
	if !pv.primed && pv.err != nil {
		return []string{"cannot reach agent " + string(pv.sid), pv.err.Error(),
			"it is still running; " + pv.prefixHint("w") + " for the agent list"}
	}
	if len(pv.info.Workspaces) > 1 {
		wsName := pv.info.Workspace
		if wsName == "" {
			wsName = "workspace"
		}
		return []string{
			"workspace " + wsName + " is empty",
			pv.prefixHint("|") + " splits right · " + pv.prefixHint("-") + " splits down",
			pv.prefixHint("t") + " switches or closes this workspace",
		}
	}
	return []string{
		pv.sessionLabel() + " has no panes left",
		pv.prefixHint("|") + " splits right · " + pv.prefixHint("-") + " splits down",
		pv.prefixHint("w") + " goes back to the agent list",
	}
}

func (pv *paneView) tooSmallLines() []string {
	return []string{
		"terminal too small for this layout",
		fmt.Sprintf("have %dx%d, need room for %d panes", pv.w, pv.h, len(pv.slots)),
		"widen the window, or " + pv.prefixHint("z") + " to zoom one pane",
	}
}

// prefixHint names a command-mode key the way a user has to type it, reading the
// prefix off the live keymap so a rebound prefix cannot be misreported.
func (pv *paneView) prefixHint(key string) string {
	return pv.keymap.Prefix.Pretty() + " " + key
}

func (pv *paneView) sessionLabel() string {
	if pv.info.Name != "" {
		return pv.info.Name
	}
	return string(pv.sid)
}

// paintCentred draws a short block of plain lines in the middle of the screen.
// Used by every degraded state, so none of them can blank the terminal.
func (pv *paneView) paintCentred(ls []string) {
	if pv.w < 1 || pv.h < 1 {
		return
	}
	// The status line owns the last row, so centre over what is left.
	body := pv.h - 1
	if body < 1 {
		body = 1
	}
	top := (body - len(ls)) / 2
	if top < 0 {
		top = 0
	}
	for i, l := range ls {
		y := top + i
		if y >= body {
			break
		}
		l = truncate(l, pv.w)
		x := (pv.w - displayWidth(l)) / 2
		if x < 0 {
			x = 0
		}
		st := pane.Style{Fg: pane.Indexed(8)}
		if i == 0 {
			st = pane.Style{Fg: pane.Indexed(12), Attrs: pane.AttrBold}
		}
		pv.scr.writeText(x, y, l, st, pv.w-x)
	}
}

// ---------------------------------------------------------------- frame

// render returns the whole pane-view frame: the buffer plus one status line.
func (pv *paneView) render() string {
	if pv.w < 1 || pv.h < 1 {
		return ""
	}
	if pv.help {
		return pv.renderHelp()
	}
	if pv.copy != nil {
		if pv.mode() == input.ModeCopy {
			return pv.renderScroll()
		}
		// The mode was reset behind the view (focus moved): drop it.
		pv.copy = nil
		pv.full = true
	}
	pv.repaint()
	body := pv.scr.frame(pv.cur)
	status := pv.renderStatus()
	// An idle frame has the same body (screen.frame returns its cached string)
	// and the same status line, so it is the same frame. Rebuilding it anyway
	// copied the whole screen on every tick: 64 KiB to 140 KiB a frame at
	// 400x120, measured by BenchmarkFrameIdle.
	if body == pv.lastBody && status == pv.lastStatus && pv.lastFrame != "" && pv.ws == nil {
		return pv.lastFrame
	}
	// The buffer is h rows tall and the status line replaces its last one, so
	// that a pane never paints over the status bar and the frame height is
	// exactly the viewport.
	frame := status
	if i := strings.LastIndexByte(body, '\n'); i >= 0 {
		frame = body[:i+1] + status
	}
	if pv.ws != nil {
		return pv.renderWorkspacePicker(frame)
	}
	pv.lastBody, pv.lastStatus, pv.lastFrame = body, status, frame
	return frame
}

// renderStatus is the one line that says where the keyboard is pointing. It is
// the only place the input mode is visible, and internal/input's Dispatcher
// doc calls that out as load-bearing: a user in command mode must be able to see
// that their next keystroke is not going to the agent.
func (pv *paneView) renderStatus() string {
	if len(pv.tabs) > 0 && pv.w >= 40 {
		return pv.renderTabs()
	}
	right := pv.modeWords()
	left := "hv · " + pv.sessionLabel()
	budget := pv.w
	if pv.w >= displayWidth(right)+12 {
		budget -= displayWidth(right) + 1
		// The right half names the agent when the keys are going to it; the left
		// need not say it twice unless it is all that fits.
		if pv.mode() == input.ModePassthrough {
			left = "hv"
		}
	}
	bits := []string{left}
	if pv.showWorkspaces() {
		if wsText := pv.workspaceSummary(max(12, budget/2)); wsText != "" {
			bits = append(bits, wsText)
		}
	}
	if len(pv.slots) > 1 {
		bits = append(bits, fmt.Sprintf("%d panes", len(pv.slots)))
	} else if !pv.grid && pv.info.Zoomed != "" && len(pv.info.Panes) > 1 {
		// Otherwise nothing on screen says the other panes still exist.
		bits = append(bits, fmt.Sprintf("zoomed: 1 of %d panes", len(pv.info.Panes)))
	}
	// The focused pane's death, on the one row that is always on screen. Its
	// border caption says the same thing, but a caption is truncated to the
	// pane's own width and a narrow pane loses it — and the pane the keyboard
	// points at is the one whose being dead the user most needs to know, since
	// it is why their typing does nothing.
	if s, ok := pv.slot(pv.focused()); ok && s.info.Exited {
		room := budget - displayWidth(strings.Join(bits, " · ")+" · ")
		bits = append(bits, pv.exitBit(s.info, room))
	}
	if pv.note != "" {
		bits = append(bits, pv.note)
	}
	if pv.status != "" {
		bits = append(bits, pv.status)
	}
	if pv.err != nil {
		bits = append(bits, "hv: "+pv.err.Error())
	}
	left = strings.Join(bits, " · ")

	style := styDim
	switch pv.mode() {
	case input.ModeCommand:
		style = styBand
	case input.ModeCopy:
		style = styBlocked
	}
	// Truncate the PLAIN text, then style it (roadmap note 1f).
	//
	// A viewport too narrow for both halves keeps the left one: which session
	// and which pane is more use than which key opens help, and a status bar
	// that renders as whitespace is the same as no status bar at all — which at
	// h == 1 would be a blank screen.
	if budget == pv.w {
		return style.Render(padRight(truncate(left, pv.w), pv.w))
	}
	line := truncate(left, budget)
	return style.Render(padRight(line, budget)) + styDim.Render(" ") +
		styText.Render(truncate(right, pv.w-displayWidth(line)-1))
}

// renderHelp is the pane view's `?` overlay, generated from the live keymap so
// it cannot name a key hv does not have. Same anti-drift rule as the Inbox's
// help: there is one table and both the resolver and the help read it.
func (pv *paneView) renderHelp() string {
	// Truncated like every other line here. It was the one line that was not,
	// and a title wider than the viewport does not just look wrong: the
	// terminal wraps it, which pushes the whole overlay down by a row and
	// scrolls its last binding off the bottom. The user opened `?` because
	// they were already lost.
	head := styTitle.Render(truncate("hv's keys: press "+pv.keymap.Prefix.Pretty()+", then one of these", pv.w))
	out := []string{head, ""}
	for _, l := range pv.helpLines() {
		out = append(out, styText.Render(l))
	}
	out = append(out, "", styDim.Render(truncate("press any key to go back", pv.w)))
	return lines(out, pv.h)
}
