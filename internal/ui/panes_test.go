package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Everything in this file runs without a TTY, without a PTY and without a child
// process: a fake session.Manager over a real layout.Tree, and pane.Fake
// backends for the grids. That is the posture the UI roadmap's testing section
// demands, and it is why the pane view was split the way it was — geometry to
// screen, damage to cell writes, key to route — with the terminal nowhere in it.

// fakeManager implements session.Manager over a real layout.Tree, so the
// geometry under test is the geometry hv ships rather than a test's idea of a
// tiling. It also implements PaneGeometry, which is the interface the pane view
// prefers.
type fakeManager struct {
	mu       sync.Mutex
	id       session.ID
	name     string
	tree     *layout.Tree
	backends map[session.PaneID]pane.PaneBackend
	panes    []session.PaneInfo

	getErr    error
	noBackend map[session.PaneID]bool
	geomErr   error
	// snapshots makes Snapshot encode the pane's Fake, so a test can put a
	// screen in front of code that reads one; off, it returns nothing, as it
	// always has for the tests that predate it.
	snapshots bool

	// Fault injection for the adversarial tests next door. forceFocus makes
	// Get report focus on a pane that is not in the pane list, which a real
	// Manager does for one sync after a pane is reaped. panicGet and
	// panicBackend make the Manager panic on the Update and render paths
	// respectively, which must cost a frame and not the user's shell.
	forceFocus   session.PaneID
	panicGet     bool
	panicBackend bool

	// sendLayout makes Info carry the encoded tree, as session.Mux and a
	// current daemon do. Off by default so the older suites keep modelling a
	// Manager that sends none.
	sendLayout bool

	// events, when set, is the stream Subscribe returns (wake_test.go).
	events     chan session.Event
	subscribes int

	// Recorded calls.
	focused   []session.PaneID
	closed    []session.PaneID
	zooms     []bool
	splits    []layout.Orient
	paneSpecs []session.PaneSpec
	killed    []session.ID
	resizes   []resizeCall
	ratios    []ratioCall
	listSeen  int
}

type ratioCall struct {
	split layout.ID
	ratio float64
}

type resizeCall struct {
	client     string
	cols, rows int
}

var _ session.Manager = (*fakeManager)(nil)
var _ PaneGeometry = (*fakeManager)(nil)

// newFakeManager builds a session with n panes, split alternately, each backed
// by a pane.Fake sized to its rectangle under the given viewport.
func newFakeManager(t *testing.T, n, cols, rows int) *fakeManager {
	t.Helper()
	ids := make([]session.PaneID, n)
	for i := range ids {
		ids[i] = session.PaneID(string(rune('a' + i)))
	}
	m := &fakeManager{
		id:        "s1",
		name:      "demo",
		backends:  map[session.PaneID]pane.PaneBackend{},
		noBackend: map[session.PaneID]bool{},
	}
	if n == 0 {
		m.tree = layout.NewEmpty(layout.DefaultConstraints)
		return m
	}
	tr, err := layout.New(ids[0], layout.DefaultConstraints)
	if err != nil {
		t.Fatalf("layout.New: %v", err)
	}
	for i, id := range ids[1:] {
		o := layout.Columns
		if i%2 == 1 {
			o = layout.Rows
		}
		if err := tr.Add(id, o); err != nil {
			t.Fatalf("layout.Add: %v", err)
		}
	}
	_ = tr.SetFocus(ids[0])
	m.tree = tr
	// Size each Fake to its content rectangle, as a real Manager would.
	g := tr.Geometry(pane.Region{Width: cols, Height: rows - 1})
	for _, id := range ids {
		r := borderInset(g[id])
		w, h := r.Width, r.Height
		if w < 1 {
			w = 1
		}
		if h < 1 {
			h = 1
		}
		f := pane.NewFake(w, h)
		f.Damage() // start clean, as a freshly painted pane is
		m.backends[id] = f
		m.panes = append(m.panes, session.PaneInfo{
			ID: id, Cols: w, Rows: h, Title: "pane " + string(id),
			Command: []string{"claude"}, Pid: 1000 + len(m.panes),
		})
	}
	return m
}

func (m *fakeManager) fake(id session.PaneID) *pane.Fake {
	if c, ok := m.backends[id].(*countingBackend); ok {
		return c.PaneBackend.(*pane.Fake)
	}
	return m.backends[id].(*pane.Fake)
}

func (m *fakeManager) info() session.Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	zoomed, _ := m.tree.Zoomed()
	focus := m.tree.Focus()
	if m.forceFocus != "" {
		focus = m.forceFocus
	}
	info := session.Info{
		ID: m.id, Name: m.name,
		Panes:   append([]session.PaneInfo(nil), m.panes...),
		Focused: focus,
		Zoomed:  zoomed,
	}
	if m.sendLayout {
		info.Layout, _ = m.tree.EncodeTree()
	}
	return info
}

func (m *fakeManager) Create(context.Context, session.CreateSpec) (session.Info, error) {
	return m.info(), nil
}
func (m *fakeManager) List(context.Context) ([]session.Info, error) {
	m.mu.Lock()
	m.listSeen++
	m.mu.Unlock()
	return []session.Info{m.info()}, nil
}
func (m *fakeManager) Get(_ context.Context, _ session.ID) (session.Info, error) {
	m.mu.Lock()
	boom := m.panicGet
	m.mu.Unlock()
	if boom {
		panic("fake manager: Get")
	}
	if m.getErr != nil {
		return session.Info{}, m.getErr
	}
	return m.info(), nil
}
func (m *fakeManager) Kill(_ context.Context, id session.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.killed = append(m.killed, id)
	return nil
}

func (m *fakeManager) NewPane(_ context.Context, _ session.ID, spec session.PaneSpec) (session.PaneInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.splits = append(m.splits, spec.Split)
	m.paneSpecs = append(m.paneSpecs, spec)
	return session.PaneInfo{}, nil
}
func (m *fakeManager) ClosePane(_ context.Context, _ session.ID, p session.PaneID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = append(m.closed, p)
	for i, pi := range m.panes {
		if pi.ID == p {
			m.panes = append(m.panes[:i], m.panes[i+1:]...)
			break
		}
	}
	return nil
}
func (m *fakeManager) Write(context.Context, session.ID, session.PaneID, []byte) error {
	return errors.New("the pane view must never use Manager.Write for input")
}
func (m *fakeManager) Resize(_ context.Context, _ session.ID, client string, cols, rows int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resizes = append(m.resizes, resizeCall{client, cols, rows})
	return nil
}
func (m *fakeManager) Focus(_ context.Context, _ session.ID, p session.PaneID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.focused = append(m.focused, p)
	return m.tree.SetFocus(p)
}
func (m *fakeManager) Zoom(_ context.Context, _ session.ID, p session.PaneID, zoom bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.zooms = append(m.zooms, zoom)
	if zoom {
		return m.tree.Zoom(p)
	}
	m.tree.Unzoom()
	return nil
}
func (m *fakeManager) SetRatio(_ context.Context, _ session.ID, split layout.ID, ratio float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ratios = append(m.ratios, ratioCall{split, ratio})
	return m.tree.SetRatio(split, ratio)
}

func (m *fakeManager) Snapshot(_ context.Context, _ session.ID, p session.PaneID, _ int) ([]byte, error) {
	m.mu.Lock()
	be, ok := m.backends[p]
	on := m.snapshots
	m.mu.Unlock()
	if !on || !ok {
		return nil, nil
	}
	s, err := be.Snapshot()
	if err != nil {
		return nil, err
	}
	return pane.EncodeSnapshot(s)
}
func (m *fakeManager) Backend(_ session.ID, p session.PaneID) (pane.PaneBackend, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.panicBackend {
		panic("fake manager: Backend")
	}
	if m.noBackend[p] {
		return nil, false
	}
	be, ok := m.backends[p]
	return be, ok
}

// Subscribe fails unless a test set events, so the view polls every pane as
// it always did and the older suites, which write to pane.Fake directly
// without announcing it, keep their meaning.
func (m *fakeManager) Subscribe(context.Context, session.ID) (<-chan session.Event, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.events == nil {
		return nil, nil, errors.New("fakeManager: no event stream")
	}
	m.subscribes++
	return m.events, func() {}, nil
}
func (m *fakeManager) Close() error { return nil }

// Geometry implements PaneGeometry from the real tree.
func (m *fakeManager) Geometry(_ session.ID, outer pane.Region) (map[session.PaneID]pane.Region, error) {
	if m.geomErr != nil {
		return nil, m.geomErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tree.Geometry(outer), nil
}

// openView builds a primed pane view over a fake manager.
func openView(t *testing.T, m *fakeManager, w, h int) *paneView {
	t.Helper()
	pv := newPaneView(m, "test")
	pv.open(m.id)
	pv.setSize(w, h)
	pv.sync(context.Background())
	return pv
}

// writeRow is the test's way of making a pane produce output: set cells on its
// Fake, which also records the damage, exactly as a real backend would.
func writeRow(f *pane.Fake, row int, text string) {
	for i, r := range []rune(text) {
		f.SetCell(i, row, pane.Cell{Content: string(r), Width: 1})
	}
}

// screenLines strips ANSI and returns the frame as plain rows.
func screenLines(frame string) []string {
	return strings.Split(ansi.Strip(frame), "\n")
}

// ---------------------------------------------------------------- geometry

// TestPaneViewPaintsPanesAtTheirRectangles is the geometry-to-screen test: a
// pane's cell (0,0) must land at its CONTENT origin, which is its layout
// rectangle inset by the border — not at the rectangle's own corner, and not at
// the screen origin.
func TestPaneViewPaintsPanesAtTheirRectangles(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)

	writeRow(m.fake("a"), 0, "LEFT")
	writeRow(m.fake("b"), 0, "RIGHT")

	rows := screenLines(pv.render())
	if len(rows) != 25 {
		t.Fatalf("frame is %d rows, want 25", len(rows))
	}

	rs, _ := pv.rects(pv.info, pv.outer())
	for id, want := range map[session.PaneID]string{"a": "LEFT", "b": "RIGHT"} {
		c := borderInset(rs[id])
		line := rows[c.Y]
		got := ansi.Cut(line, c.X, c.X+len(want))
		if got != want {
			t.Errorf("pane %s: content origin (%d,%d) holds %q, want %q\nrow: %q",
				id, c.X, c.Y, got, want, line)
		}
	}
}

// TestEveryPaneFrameRowIsExactlyTheViewportWide is the budget test. A frame row
// one cell too wide wraps, the frame grows a line, and the bottom pane loses its
// border — the same failure the Inbox's TestEveryRenderedLineFitsTheWidth
// guards, in the half of the Console that paints absolute rectangles.
func TestEveryPaneFrameRowIsExactlyTheViewportWide(t *testing.T) {
	for _, n := range []int{1, 2, 3, 5, 8} {
		for _, w := range []int{20, 40, 61, 80, 120} {
			for _, h := range []int{8, 13, 24} {
				m := newFakeManager(t, n, w, h)
				pv := openView(t, m, w, h)
				// Wide characters in the grid are the classic way a row grows:
				// a 2-cell cluster counted as one.
				for _, pi := range m.panes {
					f := m.fake(pi.ID)
					f.SetCell(0, 0, pane.Cell{Content: "日", Width: 2})
					f.SetCell(1, 0, pane.Cell{Width: 0})
					f.SetCell(2, 0, pane.Cell{Content: "x", Width: 1})
				}
				for _, line := range screenLines(pv.render()) {
					if got := ansi.StringWidth(line); got != w {
						t.Fatalf("n=%d %dx%d: row is %d cells wide, want %d: %q",
							n, w, h, got, w, line)
					}
				}
			}
		}
	}
}

// TestWideClusterAtTheRightEdgeDoesNotOverflow: a 2-cell cluster in the last
// column of a pane has nowhere to put its second half, and painting it anyway
// shifts every cell after it and tears the next pane's border off.
func TestWideClusterAtTheRightEdgeDoesNotOverflow(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")
	cols, _ := f.Size()
	f.SetCell(cols-1, 0, pane.Cell{Content: "日", Width: 2})
	for _, line := range screenLines(pv.render()) {
		if got := ansi.StringWidth(line); got != 80 {
			t.Fatalf("row is %d cells wide, want 80: %q", got, line)
		}
	}
}

// ---------------------------------------------------------------- damage

// TestQuietPaneCostsNoCellWrites is the damage-driven-repaint test, and the one
// this lane is judged on: at eight panes, re-reading every cell every tick is
// where a multiplexer starts to feel slow.
func TestQuietPaneCostsNoCellWrites(t *testing.T) {
	m := newFakeManager(t, 8, 120, 40)
	pv := openView(t, m, 120, 40)

	pv.render() // first frame: a full repaint, which is expected to cost
	if n := pv.scr.resetWrites(); n == 0 {
		t.Fatal("the first frame wrote no cells, so this test is measuring nothing")
	}

	// Nothing happened. No backend reported damage.
	pv.render()
	if n := pv.scr.resetWrites(); n != 0 {
		t.Fatalf("a quiet frame wrote %d cells, want 0", n)
	}
	pv.render()
	if n := pv.scr.resetWrites(); n != 0 {
		t.Fatalf("a second quiet frame wrote %d cells, want 0", n)
	}

	// One pane prints four cells. Only those cells may be written, and the
	// seven quiet panes must cost nothing.
	// Four 1x1 damage regions. Each is grown one column to the left, because a
	// region may start on the continuation half of a wide cluster, so the cost
	// is bounded by 2 cells per region and not by the pane's area — let alone by
	// the eight panes' area, which is 38400 cells.
	writeRow(m.fake("c"), 2, "busy")
	pv.render()
	if n := pv.scr.resetWrites(); n < 4 || n > 8 {
		t.Fatalf("a four-cell change wrote %d cells, want 4..8", n)
	}

	// And the frame really did change.
	if !strings.Contains(ansi.Strip(pv.render()), "busy") {
		t.Fatal("the damaged cells never reached the frame")
	}
}

// TestMovingCursorCostsNoCellWrites: the cursor is an overlay, not a buffered
// cell, because it moves on every keystroke and a pane whose cursor is merely
// blinking is still a quiet pane.
func TestMovingCursorCostsNoCellWrites(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	pv.scr.resetWrites()

	m.fake("a").SetCursor(pane.Cursor{X: 5, Y: 3})
	frame1 := pv.render()
	if n := pv.scr.resetWrites(); n != 0 {
		t.Fatalf("moving the cursor wrote %d cells, want 0", n)
	}
	m.fake("a").SetCursor(pane.Cursor{X: 6, Y: 3})
	frame2 := pv.render()
	if n := pv.scr.resetWrites(); n != 0 {
		t.Fatalf("moving the cursor wrote %d cells, want 0", n)
	}
	if frame1 == frame2 {
		t.Fatal("the cursor moved and the frame did not change")
	}
}

// TestCursorFollowsTheFocusedPane: the cursor is drawn for the focused pane and
// nowhere else, or a user cannot tell which pane their typing reaches.
func TestCursorFollowsTheFocusedPane(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	m.fake("a").SetCursor(pane.Cursor{X: 1, Y: 1})
	m.fake("b").SetCursor(pane.Cursor{X: 2, Y: 2})
	pv.render()

	ra := borderInset(mustRect(t, pv, "a"))
	if pv.cur != (cursorOverlay{x: ra.X + 1, y: ra.Y + 1, visible: true}) {
		t.Fatalf("cursor at %+v, want pane a's (%d,%d)", pv.cur, ra.X+1, ra.Y+1)
	}

	if err := m.Focus(context.Background(), m.id, "b"); err != nil {
		t.Fatal(err)
	}
	pv.sync(context.Background())
	pv.render()
	rb := borderInset(mustRect(t, pv, "b"))
	if pv.cur != (cursorOverlay{x: rb.X + 2, y: rb.Y + 2, visible: true}) {
		t.Fatalf("cursor at %+v, want pane b's (%d,%d)", pv.cur, rb.X+2, rb.Y+2)
	}
}

// TestHiddenCursorIsNotDrawn: an agent TUI hides the cursor while it renders,
// and a multiplexer that draws one anyway puts a block in the middle of a
// spinner.
func TestHiddenCursorIsNotDrawn(t *testing.T) {
	m := newFakeManager(t, 1, 40, 12)
	pv := openView(t, m, 40, 12)
	m.fake("a").SetCursor(pane.Cursor{X: 1, Y: 1, Hidden: true})
	pv.render()
	if pv.cur.visible {
		t.Fatalf("a hidden cursor was drawn at %+v", pv.cur)
	}
	m.fake("a").SetCursor(pane.Cursor{X: 1, Y: 1, OffScreen: true})
	pv.render()
	if pv.cur.visible {
		t.Fatalf("an off-screen cursor was drawn at %+v", pv.cur)
	}
}

func mustRect(t *testing.T, pv *paneView, id session.PaneID) pane.Region {
	t.Helper()
	s, ok := pv.slot(id)
	if !ok {
		t.Fatalf("no slot for pane %q", id)
	}
	return s.outer
}

// ---------------------------------------------------------------- input

// TestPassthroughGivesEveryKeyToTheAgent is the passthrough default, which is
// the reason hv exists rather than tmux: every key hv claims is a key the agent
// cannot see, so in passthrough it claims exactly one.
func TestPassthroughGivesEveryKeyToTheAgent(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")

	// q quits the Inbox. In a pane it is a letter, and ctrl+c is the agent's
	// interrupt, not hv's quit.
	for _, k := range []string{"q", "ctrl+c", "esc", "enter", "j", "/", "?", "x", "w", "d"} {
		if act, _ := pv.key(keyPress(k)); act != paneStay {
			t.Fatalf("%q left the pane view", k)
		}
	}
	if len(f.Keys) != 10 {
		t.Fatalf("agent received %d keys, want 10: %+v", len(f.Keys), f.Keys)
	}
	if pv.mode() != input.ModePassthrough {
		t.Fatalf("mode drifted to %v", pv.mode())
	}
	// And nothing reached the pane that does NOT have focus.
	if n := len(m.fake("b").Keys); n != 0 {
		t.Fatalf("unfocused pane received %d keys", n)
	}
}

// TestPrefixOpensCommandModeAndCommandModeDrivesHv: hv's keyboard lives behind
// one explicit chord, and the status bar says when the next keystroke is hv's.
func TestPrefixOpensCommandModeAndCommandModeDrivesHv(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")

	pv.key(keyPress(input.DefaultPrefix))
	if pv.mode() != input.ModeCommand {
		t.Fatalf("the prefix did not enter command mode (mode %v)", pv.mode())
	}
	if len(f.Keys) != 0 {
		t.Fatalf("the prefix was passed to the agent: %+v", f.Keys)
	}
	if !strings.Contains(ansi.Strip(pv.render()), "COMMAND") {
		t.Fatal("command mode is invisible in the status bar")
	}

	// prefix x closes the focused pane, through the Manager.
	_, cmd := pv.key(keyPress("x"))
	runCmd(t, cmd)
	if len(m.closed) != 1 || m.closed[0] != "a" {
		t.Fatalf("close recorded %+v, want [a]", m.closed)
	}
	// One key, then the keyboard goes back to the agent.
	if pv.mode() != input.ModePassthrough {
		t.Fatalf("mode stuck at %v after one command", pv.mode())
	}
}

// TestCommandModeSplitsAndZoomsThroughTheManager: the pane view never mutates a
// layout itself; it asks the Manager, which is the only owner of the tree.
func TestCommandModeSplitsAndZoomsThroughTheManager(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)

	for _, tc := range []struct {
		key  string
		want layout.Orient
	}{{"|", layout.Columns}, {"-", layout.Rows}} {
		pv.key(keyPress(input.DefaultPrefix))
		_, cmd := pv.key(keyPress(tc.key))
		runCmd(t, cmd)
		if len(m.splits) == 0 || m.splits[len(m.splits)-1] != tc.want {
			t.Fatalf("%q produced splits %+v, want last %v", tc.key, m.splits, tc.want)
		}
	}

	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("z"))
	runCmd(t, cmd)
	if len(m.zooms) != 1 || !m.zooms[0] {
		t.Fatalf("zoom recorded %+v, want [true]", m.zooms)
	}
}

// TestCommandModeReturnsToTheInbox: a key moves between the pane view and the
// Inbox, in both directions, and leaving never kills a pane.
func TestCommandModeReturnsToTheInbox(t *testing.T) {
	for _, key := range []string{"w", "d"} {
		m := newFakeManager(t, 2, 80, 25)
		pv := openView(t, m, 80, 25)
		pv.key(keyPress(input.DefaultPrefix))
		act, _ := pv.key(keyPress(key))
		if act != paneConsole {
			t.Fatalf("prefix %s did not return to the Console", key)
		}
		if len(m.closed) != 0 {
			t.Fatalf("prefix %s closed panes %+v: detach must never kill", key, m.closed)
		}
	}
}

// TestDirectionalFocusUsesTheLayoutRectangles: focus moves by hit-testing the
// rectangles layout produced, so left of the right-hand pane is the left-hand
// pane and nothing else.
func TestDirectionalFocusUsesTheLayoutRectangles(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	// Panes a|b side by side; focus starts on a.
	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("l")) // focus right
	runCmd(t, cmd)
	if len(m.focused) != 1 || m.focused[0] != "b" {
		t.Fatalf("focus right recorded %+v, want [b]", m.focused)
	}
	pv.sync(context.Background())
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	_, cmd = pv.key(keyPress("h")) // focus left
	runCmd(t, cmd)
	if len(m.focused) != 2 || m.focused[1] != "a" {
		t.Fatalf("focus left recorded %+v, want [.. a]", m.focused)
	}
	// There is nothing left of a, and asking must be a no-op rather than a wrap
	// or an error.
	before := len(m.focused)
	pv.sync(context.Background())
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	_, cmd = pv.key(keyPress("h"))
	runCmd(t, cmd)
	if len(m.focused) != before {
		t.Fatalf("focus left from the leftmost pane moved focus: %+v", m.focused)
	}
}

// TestDigitJumpsFocusInReadingOrder: the digits bind to what is on screen, so
// pane 2 is the second pane in reading order, not the second one the Manager
// happened to list.
func TestDigitJumpsFocusInReadingOrder(t *testing.T) {
	m := newFakeManager(t, 3, 100, 30)
	pv := openView(t, m, 100, 30)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("2"))
	runCmd(t, cmd)
	want := pv.slots[1].id
	if len(m.focused) != 1 || m.focused[0] != want {
		t.Fatalf("digit 2 focused %+v, want %q", m.focused, want)
	}
}

// TestHelpOverlaySwallowsTheNextKey: a `?` screen you can act from behind is how
// a stray x closes a pane the user cannot see.
func TestHelpOverlaySwallowsTheNextKey(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress("?"))
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "split right") {
		t.Fatalf("help overlay does not list the keymap:\n%s", out)
	}
	pv.key(keyPress("x"))
	if len(m.closed) != 0 {
		t.Fatalf("a key acted from behind the help overlay: %+v", m.closed)
	}
	if pv.help {
		t.Fatal("the help overlay did not close")
	}
}

// ---------------------------------------------------------------- mouse

// TestMouseRoutesToThePaneUnderThePointer, in pane-local coordinates. Screen
// coordinates delivered to a pane put the agent's click in the wrong place by
// exactly the pane's origin, which is the bug that makes a mouse feel broken.
func TestMouseRoutesToThePaneUnderThePointer(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()

	b, _ := pv.slot("b")
	x, y := b.content.X+3, b.content.Y+2
	_, cmd := pv.mouse(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	runCmd(t, cmd)

	fb := m.fake("b")
	if len(fb.Mice) != 1 {
		t.Fatalf("pane b received %d mouse events, want 1", len(fb.Mice))
	}
	if got := fb.Mice[0]; got.X != 3 || got.Y != 2 || got.Button != pane.MouseLeft {
		t.Fatalf("pane b received %+v, want local (3,2) left", got)
	}
	if n := len(m.fake("a").Mice); n != 0 {
		t.Fatalf("pane a received %d mouse events from a click in b", n)
	}
	// A click in an unfocused pane focuses it.
	if len(m.focused) != 1 || m.focused[0] != "b" {
		t.Fatalf("clicking pane b recorded focus %+v, want [b]", m.focused)
	}
}

// TestWheelDoesNotStealFocus: scrolling a pane you are reading must not take the
// keyboard away from the pane you are typing in.
func TestWheelDoesNotStealFocus(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	b, _ := pv.slot("b")
	pv.mouse(tea.MouseWheelMsg{X: b.content.X + 1, Y: b.content.Y + 1, Button: tea.MouseWheelDown})
	if len(m.focused) != 0 {
		t.Fatalf("the wheel moved focus: %+v", m.focused)
	}
	if n := len(m.fake("b").Mice); n != 1 {
		t.Fatalf("pane b received %d wheel events, want 1", n)
	}
}

// TestClickOnABorderFocusesAndNothingMore: the border is hv's, not the agent's.
func TestClickOnABorderFocusesAndNothingMore(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	b, _ := pv.slot("b")
	_, cmd := pv.mouse(tea.MouseClickMsg{X: b.outer.X, Y: b.outer.Y, Button: tea.MouseLeft})
	runCmd(t, cmd)
	if len(m.focused) != 1 || m.focused[0] != "b" {
		t.Fatalf("a border click recorded focus %+v, want [b]", m.focused)
	}
	if n := len(m.fake("b").Mice); n != 0 {
		t.Fatalf("a border click was delivered to the agent (%d events)", n)
	}
}

// ---------------------------------------------------------------- paste

// TestPasteKeepsTheGate. THE PERMANENT GATE, through the Console: a multi-line
// paste must arrive as ONE call carrying the whole payload, unsubmitted, and hv
// must not add the ESC[200~/ESC[201~ markers itself — the backend adds them only
// if the program enabled DECSET 2004, and a pre-wrapped payload re-opens the
// prompt injection with Enter attached.
func TestPasteKeepsTheGate(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")

	const payload = "line one\nline two\nline three"
	pv.paste(payload)

	if len(f.Pastes) != 1 {
		t.Fatalf("paste arrived as %d calls, want 1 (zellij#3865 is exactly this bug)", len(f.Pastes))
	}
	got := string(f.Pastes[0])
	if !strings.Contains(got, "line one") || !strings.Contains(got, "line three") {
		t.Fatalf("paste lost content: %q", got)
	}
	if strings.Count(got, "\n") != 2 {
		t.Fatalf("paste has %d newlines, want 2: %q", strings.Count(got, "\n"), got)
	}
	if strings.Contains(got, input.PasteStart) || strings.Contains(got, input.PasteEnd) {
		t.Fatalf("the Console pre-wrapped the payload in paste markers: %q", got)
	}
	if len(f.Keys) != 0 {
		t.Fatalf("a paste produced %d key presses: a paste is not a sequence of keys", len(f.Keys))
	}
}

// TestPasteWithAnEmbeddedEndMarkerIsSanitised: a payload carrying ESC[201~ would
// otherwise close the bracket early and hand the rest to the shell with Enter
// attached. The sanitiser strips it and the Console says so.
func TestPasteWithAnEmbeddedEndMarkerIsSanitised(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")

	pv.paste("safe" + input.PasteEnd + "\rrm -rf /\r")
	if len(f.Pastes) != 1 {
		t.Fatalf("paste arrived as %d calls, want 1", len(f.Pastes))
	}
	got := string(f.Pastes[0])
	if strings.Contains(got, input.PasteEnd) || strings.Contains(got, input.PasteStart) {
		t.Fatalf("an embedded end marker survived: %q", got)
	}
	if !strings.Contains(pv.status, "marker") {
		t.Fatalf("the Console did not report the stripped marker, status was %q", pv.status)
	}
}

// TestPasteNeverGoesThroughManagerWrite: Manager.Write is documented as raw
// bytes and explicitly not for keystrokes or pastes, because it bypasses the
// sanitiser. The fake returns an error from Write so any use of it would show up
// in the status bar.
func TestPasteNeverGoesThroughManagerWrite(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.paste("hello\nworld")
	pv.key(keyPress("a"))
	if strings.Contains(pv.status, "Manager.Write") {
		t.Fatalf("input went through Manager.Write: %q", pv.status)
	}
}

// ---------------------------------------------------------------- borders

// TestFocusIsObviousWithoutColour: colour is never the only carrier. Strip every
// escape and the focused pane must still be the one with the heavy box.
func TestFocusIsObviousWithoutColour(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	plain := ansi.Strip(pv.render())
	if !strings.Contains(plain, heavyBox.tl) {
		t.Fatalf("no heavy box anywhere: the focused pane is invisible without colour\n%s", plain)
	}
	if !strings.Contains(plain, lightBox.tl) {
		t.Fatalf("no light box anywhere: every pane looks focused\n%s", plain)
	}
	// And the heavy box belongs to the focused pane's rectangle.
	rows := screenLines(pv.render())
	a, _ := pv.slot("a")
	if got := ansi.Cut(rows[a.outer.Y], a.outer.X, a.outer.X+1); got != heavyBox.tl {
		t.Fatalf("focused pane's top-left is %q, want %q", got, heavyBox.tl)
	}
	b, _ := pv.slot("b")
	if got := ansi.Cut(rows[b.outer.Y], b.outer.X, b.outer.X+1); got != lightBox.tl {
		t.Fatalf("unfocused pane's top-left is %q, want %q", got, lightBox.tl)
	}
}

// TestFocusChangeRedrawsBorders: a focus change that does not repaint the boxes
// leaves two panes looking focused.
func TestFocusChangeRedrawsBorders(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	if err := m.Focus(context.Background(), m.id, "b"); err != nil {
		t.Fatal(err)
	}
	pv.sync(context.Background())
	rows := screenLines(pv.render())
	b, _ := pv.slot("b")
	if got := ansi.Cut(rows[b.outer.Y], b.outer.X, b.outer.X+1); got != heavyBox.tl {
		t.Fatalf("newly focused pane's top-left is %q, want %q", got, heavyBox.tl)
	}
	a, _ := pv.slot("a")
	if got := ansi.Cut(rows[a.outer.Y], a.outer.X, a.outer.X+1); got != lightBox.tl {
		t.Fatalf("the old focus kept its heavy box (%q)", got)
	}
}

// ---------------------------------------------------------------- degrade

// TestExitedPaneSaysWhy. The Manager keeps the last grid, so the content stays;
// what must be added is the reason, because a pane that stopped and a pane that
// is quiet look identical otherwise.
func TestExitedPaneSaysWhy(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	writeRow(m.fake("a"), 0, "last words")
	m.panes[0].Exited = true
	m.panes[0].ExitErr = "signal: killed"
	pv := openView(t, m, 80, 25)

	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "EXITED") || !strings.Contains(out, "signal: killed") {
		t.Fatalf("an exited pane does not say why:\n%s", out)
	}
	if !strings.Contains(out, "last words") {
		t.Fatalf("an exited pane lost its last grid:\n%s", out)
	}
}

// TestExitedPaneWithNoBackendStillExplainsItself: the Manager may have let the
// backend go. A blank rectangle reads as a working pane with nothing in it,
// which is the one thing it is not.
func TestExitedPaneWithNoBackendStillExplainsItself(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	m.panes[0].Exited = true
	m.panes[0].ExitErr = "exit status 1"
	m.noBackend["a"] = true
	pv := openView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "exit status 1") {
		t.Fatalf("a backend-less exited pane is blank:\n%s", out)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("the frame is blank")
	}
}

// TestSessionWithNoPanesExplainsItself rather than showing an empty screen.
func TestSessionWithNoPanesExplainsItself(t *testing.T) {
	m := newFakeManager(t, 0, 80, 25)
	pv := openView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "no panes") {
		t.Fatalf("an empty session does not explain itself:\n%s", out)
	}
	if !strings.Contains(out, "agent list") {
		t.Fatalf("an empty session offers no way out:\n%s", out)
	}
	if rows := screenLines(pv.render()); len(rows) != 25 {
		t.Fatalf("frame is %d rows, want 25", len(rows))
	}
}

// TestTerminalTooSmallSaysSoAndNeverBlanks. Below a usable size the honest
// answer is what it needs, not borders painted over each other.
func TestTerminalTooSmallSaysSoAndNeverBlanks(t *testing.T) {
	for _, sz := range [][2]int{{4, 3}, {10, 4}, {20, 4}, {6, 10}, {1, 1}, {0, 0}} {
		m := newFakeManager(t, 4, 80, 25)
		pv := openView(t, m, sz[0], sz[1])
		out := pv.render()
		if sz[0] < 1 || sz[1] < 1 {
			if out != "" {
				t.Fatalf("%dx%d rendered %q, want nothing at a zero viewport", sz[0], sz[1], out)
			}
			continue
		}
		plain := ansi.Strip(out)
		if strings.TrimSpace(plain) == "" {
			t.Fatalf("%dx%d rendered a blank screen", sz[0], sz[1])
		}
		for _, line := range strings.Split(plain, "\n") {
			if got := ansi.StringWidth(line); got != sz[0] {
				t.Fatalf("%dx%d: row is %d cells, want %d: %q", sz[0], sz[1], got, sz[0], line)
			}
		}
	}
}

// TestManagerErrorMidRenderKeepsTheLastGoodFrame: the same degrade rule the
// Inbox uses. A failed poll costs freshness, not the screen.
func TestManagerErrorMidRenderKeepsTheLastGoodFrame(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	writeRow(m.fake("a"), 0, "still here")
	before := ansi.Strip(pv.render())

	m.getErr = errors.New("upstash is down")
	pv.sync(context.Background())
	after := ansi.Strip(pv.render())

	if !strings.Contains(after, "still here") {
		t.Fatalf("a Manager error blanked the panes:\n%s", after)
	}
	if !strings.Contains(after, "upstash is down") {
		t.Fatalf("a Manager error is invisible:\n%s", after)
	}
	if a, b := strings.Split(before, "\n"), strings.Split(after, "\n"); len(a) != len(b) {
		t.Fatalf("the frame changed shape on an error (%d vs %d rows)", len(a), len(b))
	}
}

// TestGeometryErrorFallsBackToAProvisionalLayout, labelled as such: a layout the
// user arranged and a layout hv guessed must not look identical.
func TestGeometryErrorFallsBackToAProvisionalLayout(t *testing.T) {
	m := newFakeManager(t, 3, 80, 25)
	m.geomErr = errors.New("tree is gone")
	pv := openView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "tree is gone") {
		t.Fatalf("a geometry error is invisible:\n%s", out)
	}
	if len(pv.slots) != 3 {
		t.Fatalf("the fallback dropped panes: %d slots, want 3", len(pv.slots))
	}
	// Still an exact tiling: no two panes overlap.
	assertNoOverlap(t, pv.slots)
}

// TestProvisionalLayoutIsLabelledAndTiles covers a Manager that implements
// neither optional geometry interface at all.
func TestProvisionalLayoutIsLabelledAndTiles(t *testing.T) {
	m := newFakeManager(t, 4, 80, 25)
	pv := newPaneView(bareManager{m}, "test")
	pv.open(m.id)
	pv.setSize(80, 25)
	pv.sync(context.Background())
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "provisional") {
		t.Fatalf("a guessed layout is not labelled:\n%s", out)
	}
	if len(pv.slots) != 4 {
		t.Fatalf("%d slots, want 4", len(pv.slots))
	}
	assertNoOverlap(t, pv.slots)
}

// bareManager hides the optional geometry interfaces, so the fallback path is
// reachable from a test.
type bareManager struct{ inner session.Manager }

func (b bareManager) Create(ctx context.Context, s session.CreateSpec) (session.Info, error) {
	return b.inner.Create(ctx, s)
}
func (b bareManager) List(ctx context.Context) ([]session.Info, error) { return b.inner.List(ctx) }
func (b bareManager) Get(ctx context.Context, id session.ID) (session.Info, error) {
	return b.inner.Get(ctx, id)
}
func (b bareManager) Kill(ctx context.Context, id session.ID) error { return b.inner.Kill(ctx, id) }
func (b bareManager) NewPane(ctx context.Context, id session.ID, s session.PaneSpec) (session.PaneInfo, error) {
	return b.inner.NewPane(ctx, id, s)
}
func (b bareManager) ClosePane(ctx context.Context, id session.ID, p session.PaneID) error {
	return b.inner.ClosePane(ctx, id, p)
}
func (b bareManager) Write(ctx context.Context, id session.ID, p session.PaneID, by []byte) error {
	return b.inner.Write(ctx, id, p, by)
}
func (b bareManager) Resize(ctx context.Context, id session.ID, c string, w, h int) error {
	return b.inner.Resize(ctx, id, c, w, h)
}
func (b bareManager) Focus(ctx context.Context, id session.ID, p session.PaneID) error {
	return b.inner.Focus(ctx, id, p)
}
func (b bareManager) Zoom(ctx context.Context, id session.ID, p session.PaneID, z bool) error {
	return b.inner.Zoom(ctx, id, p, z)
}
func (b bareManager) Snapshot(ctx context.Context, id session.ID, p session.PaneID, n int) ([]byte, error) {
	return b.inner.Snapshot(ctx, id, p, n)
}
func (b bareManager) Backend(id session.ID, p session.PaneID) (pane.PaneBackend, bool) {
	return b.inner.Backend(id, p)
}
func (b bareManager) Subscribe(ctx context.Context, id session.ID) (<-chan session.Event, func(), error) {
	return b.inner.Subscribe(ctx, id)
}
func (b bareManager) Close() error { return b.inner.Close() }

func assertNoOverlap(t *testing.T, slots []paneSlot) {
	t.Helper()
	for i := range slots {
		for j := i + 1; j < len(slots); j++ {
			a, b := slots[i].outer, slots[j].outer
			if spansOverlap(a.X, a.Width, b.X, b.Width) && spansOverlap(a.Y, a.Height, b.Y, b.Height) {
				t.Fatalf("panes %s %+v and %s %+v overlap", slots[i].id, a, slots[j].id, b)
			}
		}
	}
}

// TestNoManagerIsNotACrash: a Console built without one must still render the
// pane view's degraded screen rather than panic, because cmd/hv can be built
// either way.
func TestNoManagerIsNotACrash(t *testing.T) {
	pv := newPaneView(nil, "")
	pv.setSize(40, 12)
	pv.sync(context.Background())
	out := ansi.Strip(pv.render())
	if strings.TrimSpace(out) == "" {
		t.Fatal("a managerless pane view rendered nothing")
	}
	pv.key(keyPress("a"))
	pv.paste("x")
	pv.mouse(tea.MouseClickMsg{X: 1, Y: 1, Button: tea.MouseLeft})
}

// ---------------------------------------------------------------- resize

// TestResizeReportsTheViewportAndRepaintsFromTheResult: never assume your own
// size won. The Manager applies the smallest-attached-viewport rule, so the
// client reports and then paints what came back.
//
// INVERTED by the verification pass. This test used to assert that a 100x30
// terminal was reported to the Manager as 100x30, which was the defect rather
// than the contract: the view does not paint panes over 100x30, it paints them
// over 100x29 minus a border ring per pane, and a Manager sizes the PTY to the
// tiling of whatever it was told. The assertion is now the invariant —
// reportSize is handed what drawSize computed, and that is never bigger than
// what is on screen. See TestResizeReportsTheSizeTheViewActuallyDraws.
func TestResizeReportsTheViewportAndRepaintsFromTheResult(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()

	pv.setSize(100, 30)
	cols, rows := pv.drawSize(100, 30)
	if err := pv.reportSize(context.Background(), cols, rows); err != nil {
		t.Fatal(err)
	}
	if len(m.resizes) != 1 {
		t.Fatalf("resize reported %+v, want one call", m.resizes)
	}
	if got := m.resizes[0]; got.client != "test" || got.cols >= 100 || got.rows >= 30 {
		t.Fatalf("resize reported %+v, want a size smaller than the raw 100x30 viewport", got)
	}
	lines := screenLines(pv.render())
	if len(lines) != 30 {
		t.Fatalf("frame is %d rows after a resize, want 30", len(lines))
	}
	for _, l := range lines {
		if got := ansi.StringWidth(l); got != 100 {
			t.Fatalf("row is %d cells after a resize, want 100: %q", got, l)
		}
	}
	// The pane rectangles came from the Manager's geometry at the NEW size, and
	// a backend that is still the old size is clipped, not read out of bounds.
	// The old version of this loop had an empty body and asserted nothing.
	for _, s := range pv.slots {
		bc, br := s.be.Size()
		if bc > s.content.Width || br > s.content.Height {
			t.Fatalf("pane %s: backend %dx%d is larger than the %dx%d painted for it, so its edge is cropped",
				s.id, bc, br, s.content.Width, s.content.Height)
		}
	}
}

// TestBackendSmallerThanItsRectangleIsClipped: the smallest-attached-viewport
// rule means a backend can legitimately be smaller than the rectangle layout
// gave it. The slack is blank, not an out-of-bounds read and not a panic.
func TestBackendSmallerThanItsRectangleIsClipped(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	if err := m.fake("a").Resize(10, 4); err != nil {
		t.Fatal(err)
	}
	writeRow(m.fake("a"), 0, "small")
	out := pv.render()
	if !strings.Contains(ansi.Strip(out), "small") {
		t.Fatal("content from a smaller backend never arrived")
	}
	for _, l := range screenLines(out) {
		if got := ansi.StringWidth(l); got != 80 {
			t.Fatalf("row is %d cells, want 80: %q", got, l)
		}
	}
}

// ---------------------------------------------------------------- the Inbox

// TestInboxStillBehavesWithAManagerAttached is the no-regression test. The
// Console with a Manager, in modeList, must render and key exactly as the Phase
// 1 Inbox did.
func TestInboxStillBehavesWithAManagerAttached(t *testing.T) {
	mgr := newFakeManager(t, 2, 80, 25)

	plain := renderModel(100, 30)
	plain.annotator = nil
	withMgr := renderModel(100, 30)
	withMgr.annotator = nil
	withMgr.panes = newPaneView(mgr, "test")

	if a, b := plain.render(), withMgr.render(); a != b {
		t.Fatalf("attaching a Manager changed the Inbox frame:\n--- without ---\n%s\n--- with ---\n%s", a, b)
	}

	// And the Inbox's keys still resolve through mapKey, untouched.
	for _, tc := range []struct {
		key  string
		want action
	}{{"j", actDown}, {"k", actUp}, {"q", actQuit}, {"/", actFilter}, {"?", actHelp}} {
		if got := mapKey(tc.key, tc.key, modeList); got.Action != tc.want {
			t.Fatalf("%q maps to %q with a Manager attached, want %q", tc.key, got.Action, tc.want)
		}
	}
	// modePanes claims nothing in the Console's table: every key there belongs
	// to the agent.
	for _, b := range bindings {
		if b.modes.has(modePanes) {
			t.Fatalf("the Console's table claims %v in modePanes: that is a key the agent cannot see", b.keys)
		}
	}
}

// TestAttachOnAnOwnedSessionOpensThePaneView, and on one hv does NOT own keeps
// the Phase 1 handoff. Both halves matter: handing the terminal away is still
// the correct primitive for a session another process owns.
func TestAttachOnAnOwnedSessionOpensThePaneView(t *testing.T) {
	mgr := newFakeManager(t, 2, 80, 25)

	m := renderModel(100, 30)
	m.annotator = nil
	m.panes = newPaneView(mgr, "test")
	m.width, m.height = 100, 30

	// Not owned yet: the handoff path runs and the mode does not change.
	m.focusID = m.visible()[0].Session.ID
	m.activate()
	if m.mode == modePanes {
		t.Fatal("an unowned session opened the pane view")
	}

	// Now hv owns it.
	id := m.visible()[0].Session.ID
	m.owned = map[string]session.ID{id: mgr.id}
	m.activate()
	if m.mode != modePanes {
		t.Fatalf("an hv-owned session did not open the pane view (mode %v)", m.mode)
	}
	if m.panes.sid != mgr.id {
		t.Fatalf("the pane view opened on %q, want %q", m.panes.sid, mgr.id)
	}
	if !strings.Contains(ansi.Strip(m.render()), "pane a") {
		t.Fatalf("the Console is not rendering panes:\n%s", ansi.Strip(m.render()))
	}

	// And leaving goes back to the Inbox without killing anything.
	m.leavePanes()
	if m.mode != modeList {
		t.Fatalf("leaving the pane view landed in mode %v", m.mode)
	}
	if len(mgr.closed) != 0 {
		t.Fatalf("leaving the pane view closed panes: %+v", mgr.closed)
	}
}

// TestOwnedSessionIsMatchedOnEveryIdentity: a fleet row and a Manager session
// are discovered by different means and need not share an id.
func TestOwnedSessionIsMatchedOnEveryIdentity(t *testing.T) {
	m := newModel(Options{Manager: newFakeManager(t, 1, 80, 25), Client: "test"})
	m.annotator = nil
	m.owned = map[string]session.ID{"abc": "s1", "named": "s2"}

	for _, tc := range []struct {
		name string
		s    fleet.Session
		want session.ID
		ok   bool
	}{
		{"by id", fleet.Session{ID: "abc"}, "s1", true},
		{"by conversation uuid", fleet.Session{ID: "pid:7", SessionID: "abc"}, "s1", true},
		{"by name", fleet.Session{ID: "pid:7", Name: "named"}, "s2", true},
		{"no match", fleet.Session{ID: "pid:9", Name: "other"}, "", false},
	} {
		got, ok := m.ownedSession(tc.s)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: got (%q,%v), want (%q,%v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// TestKeyPressInPaneModeNeverReachesTheConsoleKeymap is the routing invariant,
// asserted at the Update level rather than inside the pane view: a `q` that
// reached mapKey would quit hv out from under a running agent.
func TestKeyPressInPaneModeNeverReachesTheConsoleKeymap(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := newModel(Options{Manager: mgr, Client: "test"})
	m.annotator = nil
	m.width, m.height = 80, 25
	m.enterPanes(mgr.id)
	m.panes.sync(context.Background())

	for _, k := range []string{"q", "ctrl+c", "n", "s", "r"} {
		_, cmd := m.Update(keyPress(k))
		if cmd != nil {
			// A quit arrives as a tea.Cmd; running one here would be a test
			// that quits itself. Assert instead that the agent got the key.
			_ = cmd
		}
	}
	if n := len(mgr.fake("a").Keys); n != 5 {
		t.Fatalf("the agent received %d of 5 keys; the Console ate the rest", n)
	}
	if m.mode != modePanes {
		t.Fatalf("a passthrough key changed the Console's mode to %v", m.mode)
	}
}

// ---------------------------------------------------------------- helpers

// keyPress builds a bubbletea key press from a chord spelling, going through
// input's own parser so a test cannot invent a key name the keymap does not use.
func keyPress(chord string) tea.KeyPressMsg {
	c := input.MustParseChord(chord)
	k := tea.Key{}
	ev := c.Event()
	if ev.Text != "" {
		k.Text = ev.Text
		k.Code = []rune(ev.Text)[0]
	} else {
		k.Code = codeRune(ev.Code)
	}
	if ev.Mods&pane.ModCtrl != 0 {
		k.Mod |= tea.ModCtrl
	}
	if ev.Mods&pane.ModAlt != 0 {
		k.Mod |= tea.ModAlt
	}
	if ev.Mods&pane.ModShift != 0 {
		k.Mod |= tea.ModShift
	}
	return tea.KeyPressMsg(k)
}

// codeRune maps input's canonical key names onto bubbletea's key codes. Only the
// names the tests use; anything else is a rune.
func codeRune(name string) rune {
	switch name {
	case input.KeyEnter:
		return tea.KeyEnter
	case input.KeyEsc:
		return tea.KeyEscape
	case input.KeyTab:
		return tea.KeyTab
	case input.KeySpace:
		return tea.KeySpace
	case input.KeyBackspace:
		return tea.KeyBackspace
	case input.KeyUp:
		return tea.KeyUp
	case input.KeyDown:
		return tea.KeyDown
	case input.KeyLeft:
		return tea.KeyLeft
	case input.KeyRight:
		return tea.KeyRight
	case input.KeyHome:
		return tea.KeyHome
	case input.KeyEnd:
		return tea.KeyEnd
	case input.KeyPgUp:
		return tea.KeyPgUp
	case input.KeyPgDown:
		return tea.KeyPgDown
	case input.KeyInsert:
		return tea.KeyInsert
	case input.KeyDelete:
		return tea.KeyDelete
	}
	if r := []rune(name); len(r) == 1 {
		return r[0]
	}
	return 0
}

// runCmd executes a tea.Cmd synchronously, the way the runtime would, so a test
// can assert what reached the Manager.
func runCmd(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		return nil
	}
	return cmd()
}

func TestHelpWarnsOnlyForTheFocusedAgentsKeys(t *testing.T) {
	mgr := newFakeManager(t, 3, 80, 24)
	mgr.panes[0].Command = []string{"gemini"}
	mgr.panes[1].Command = []string{"claude"}
	mgr.panes[2].Command = []string{"codex"}
	pv := openView(t, mgr, 80, 24)
	km, err := input.NewKeymap("ctrl+s", input.DefaultBindings())
	if err != nil {
		t.Fatal(err)
	}
	pv.keymap = km
	for _, tc := range []struct {
		id   session.PaneID
		warn bool
	}{{"a", true}, {"b", false}, {"c", false}, {"a", true}} {
		if err := mgr.Focus(context.Background(), mgr.id, tc.id); err != nil {
			t.Fatal(err)
		}
		pv.sync(context.Background())
		got := strings.Contains(pv.renderHelp(), "Gemini CLI: toggle mouse mode")
		if got != tc.warn {
			t.Errorf("pane %s: conflict warning = %t, want %t", tc.id, got, tc.warn)
		}
	}
}
