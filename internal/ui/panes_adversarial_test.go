package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// This file is the adversary's half of panes_test.go.
//
// panes.go and panekeys.go were written and tested by one agent and reviewed by
// nobody, so the tests next door assert the author's intent, which is not the
// same as the author's behaviour. Everything here was written by reading the
// code for a way to hurt a real user, then pinning what it found. Each test
// names the user-visible failure it protects against, and the ones that
// uncovered a defect say which fix they are the regression test for.
//
// The harness is panes_test.go's: fakeManager over a real layout.Tree, pane.Fake
// backends. There is deliberately no second harness.

// ---------------------------------------------------------------- resize reporting

// TestResizeReportsTheSizeTheViewActuallyDraws is the fix for defect 1.
//
// The view does not draw panes over the whole terminal. It keeps the last row
// for the status line, and it draws a border ring around each pane and paints
// cells only INSIDE it. A Manager sizes the PTY to the rectangle it tiles out of
// the viewport the client reported (session.Mux.applyGeometryLocked does exactly
// that), so reporting the raw terminal size tells the agent it has rows and
// columns that are never on screen. For Claude Code those are the bottom of its
// input box and the column its cursor sits in: the user types and sees nothing
// move.
//
// Before the fix reportSize passed the raw viewport through, and this test failed
// with "told the manager 80x25, paints 78x22".
func TestResizeReportsTheSizeTheViewActuallyDraws(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()

	w, h := pv.drawSize(80, 25)
	if err := pv.reportSize(context.Background(), w, h); err != nil {
		t.Fatal(err)
	}
	s, ok := pv.slot("a")
	if !ok {
		t.Fatal("no slot for the only pane")
	}
	if len(m.resizes) != 1 {
		t.Fatalf("resize reported %d times, want 1: %+v", len(m.resizes), m.resizes)
	}
	got := m.resizes[0]
	if got.cols != s.content.Width || got.rows != s.content.Height {
		t.Fatalf("told the manager %dx%d, paints %dx%d",
			got.cols, got.rows, s.content.Width, s.content.Height)
	}
}

// TestReportedSizeIsNeverLargerThanAnyPaneCanShow generalises the above to a
// split layout: whatever the reported viewport is, tiling it must not hand any
// pane a grid wider or taller than the cells the view paints for that pane. A
// grid larger than its content rectangle is cropped silently, and a cropped
// bottom row is where an agent's prompt lives.
func TestReportedSizeIsNeverLargerThanAnyPaneCanShow(t *testing.T) {
	for _, n := range []int{1, 2, 3, 4} {
		m := newFakeManager(t, n, 80, 25)
		pv := openView(t, m, 80, 25)
		pv.render()
		w, h := pv.drawSize(80, 25)

		// What the Manager would make of that report: tile it with the same
		// layout the Manager holds.
		rects, err := m.Geometry(m.id, pane.Region{Width: w, Height: h})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range pv.slots {
			r := rects[s.id]
			if r.Width > s.content.Width || r.Height > s.content.Height {
				t.Fatalf("%d panes: pane %s would be sized %dx%d but only %dx%d is painted",
					n, s.id, r.Width, r.Height, s.content.Width, s.content.Height)
			}
		}
	}
}

// ---------------------------------------------------------------- stale rectangles

// TestBackendShrinkingDoesNotLeaveAStaleRectangle is the fix for defect 2.
//
// A backend can shrink under the view: the Manager applies the
// smallest-attached-viewport rule, so a second client attaching at a smaller
// size resizes every PTY down. The cells outside the new grid are no longer
// addressable, so no damage region can ever cover them again — the view has to
// notice the size change itself. Before the fix sameSlots ignored the backend's
// size, nothing forced a full repaint, and the text from the old larger grid
// stayed painted inside the pane's border for the rest of the session.
func TestBackendShrinkingDoesNotLeaveAStaleRectangle(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	writeRow(m.fake("a"), 0, "hello world")
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "hello world") {
		t.Fatalf("the pane never painted:\n%s", out)
	}

	if err := m.fake("a").Resize(5, 4); err != nil {
		t.Fatal(err)
	}
	out := ansi.Strip(pv.render())
	if strings.Contains(out, "world") {
		t.Fatalf("text outside the shrunk grid is still on screen:\n%s", out)
	}
}

// TestBackendGrowingPaintsTheNewArea is the same hazard the other way round: a
// grid that grows must have its new rows painted, not left as whatever the
// border-clear left behind.
func TestBackendGrowingPaintsTheNewArea(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	if err := m.fake("a").Resize(10, 3); err != nil {
		t.Fatal(err)
	}
	pv.render()
	if err := m.fake("a").Resize(40, 10); err != nil {
		t.Fatal(err)
	}
	writeRow(m.fake("a"), 8, "row eight")
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "row eight") {
		t.Fatalf("content in the grown grid never painted:\n%s", out)
	}
}

// ---------------------------------------------------------------- lifecycle

// TestFocusOnAPaneThatIsGoneStillTakesKeys is the fix for defect 3.
//
// session.Info.Focused is the Manager's word, and it can name a pane the view
// has no rectangle for: a pane that exited and was reaped between two syncs, or
// a pane hidden behind a zoom. Before the fix the dispatcher was bound to a nil
// target in that state, so every keystroke was silently dropped, the cursor was
// hidden and no border was heavy — a frozen terminal with nothing on screen to
// explain it. The only escape was guessing at a digit jump.
func TestFocusOnAPaneThatIsGoneStillTakesKeys(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()

	// The Manager now reports focus on a pane that is not in the pane list.
	m.mu.Lock()
	m.forceFocus = "ghost"
	m.mu.Unlock()
	pv.sync(context.Background())
	pv.render()

	if _, ok := pv.slot(pv.focused()); !ok {
		t.Fatalf("focus resolved to %q, which has no rectangle", pv.focused())
	}
	pv.key(keyPress("a"))
	total := len(m.fake("a").Keys) + len(m.fake("b").Keys)
	if total != 1 {
		t.Fatalf("the agent received %d of 1 keys while focus named a dead pane", total)
	}
}

// TestFocusFallbackIsVisibleOnScreen: the fallback is only honest if the user
// can see which pane their keys are going to. A heavy border on no pane, or on a
// different pane than the one taking the keys, is worse than the freeze.
func TestFocusFallbackIsVisibleOnScreen(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	m.mu.Lock()
	m.forceFocus = "ghost"
	m.mu.Unlock()
	pv.sync(context.Background())
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "┏") {
		t.Fatalf("no pane is drawn as focused, so the keyboard is invisible:\n%s", out)
	}
	// And the cursor overlay sits in the pane that is taking the keys.
	s, ok := pv.slot(pv.focused())
	if !ok {
		t.Fatal("focus still unresolvable")
	}
	if !pv.cur.visible || pv.cur.x < s.content.X || pv.cur.x >= s.content.X+s.content.Width {
		t.Fatalf("cursor %+v is not in the focused pane %+v", pv.cur, s.content)
	}
}

// TestAPanicInTheManagerCostsAFrameNotTheShell is the fix for defect 4.
//
// Every tea.Cmd in this package recovers, because a panic in a Cmd goroutine
// takes the process down and the user's terminal with it. sync() and
// buildSlots() are worse than a Cmd: they run on the Update and render paths, so
// a Manager that panics in Get or Backend killed hv from inside View(). Before
// the fix this test panicked rather than failed.
func TestAPanicInTheManagerCostsAFrameNotTheShell(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()

	m.mu.Lock()
	m.panicGet, m.panicBackend = true, true
	m.mu.Unlock()

	pv.sync(context.Background())
	out := ansi.Strip(pv.render())
	if strings.TrimSpace(out) == "" {
		t.Fatal("a panicking Manager blanked the screen")
	}
	if pv.err == nil {
		t.Fatal("a panicking Manager was not reported in the status bar")
	}
	if !strings.Contains(out, "hv: session unavailable") {
		t.Fatalf("the status bar does not say the Manager failed:\n%s", out)
	}
}

// TestManagerErrorOnEveryCallStillExplainsItself: a Manager that only ever
// errors must leave the user a screen that says so, and the panes it cannot
// read are still running, which the text has to say or the user kills them.
func TestManagerErrorOnEveryCallStillExplainsItself(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	m.getErr = errors.New("rpc: connection refused")
	pv := newPaneView(m, "test")
	pv.open(m.id)
	pv.setSize(60, 20)
	pv.sync(context.Background())
	out := ansi.Strip(pv.render())
	for _, want := range []string{"cannot reach agent", "connection refused", "still running"} {
		if !strings.Contains(out, want) {
			t.Fatalf("degraded screen does not mention %q:\n%s", want, out)
		}
	}
}

// TestOpeningAnotherSessionDropsTheOldOnesState is the fix for defect 5.
//
// open() cleared the Info but not the slot table, the Manager error or the
// layout note. The stale slots carry the OLD session's backends, and bindTarget
// reads them: a key pressed between open() and the first paint could be written
// into a pane of the session the user just left. The stale error also made the
// new session's first frame claim it was unreadable.
func TestOpeningAnotherSessionDropsTheOldOnesState(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	pv.err = errors.New("stale")
	pv.status = "stale"
	pv.note = "provisional layout"

	pv.open("s2")
	if len(pv.slots) != 0 {
		t.Fatalf("opening another session kept %d slots from the old one", len(pv.slots))
	}
	if pv.err != nil || pv.status != "" || pv.note != "" {
		t.Fatalf("stale state survived open: err=%v status=%q note=%q", pv.err, pv.status, pv.note)
	}
}

// TestAKeyBeforeTheFirstPaintGoesToTheRightSession pins the consequence of the
// above at the key-routing level, which is where it would have hurt.
func TestAKeyBeforeTheFirstPaintGoesToTheRightSession(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	pv.open("s2") // a session this Manager does not have
	pv.key(keyPress("z"))
	if n := len(m.fake("a").Keys) + len(m.fake("b").Keys); n != 0 {
		t.Fatalf("%d keys landed in the previous session's panes", n)
	}
}

// TestAnExitedFocusedPaneDoesNotTakeTheCursor: a dead pane must not show a
// cursor, or the user sits typing at a prompt that cannot answer.
func TestAnExitedFocusedPaneDoesNotTakeTheCursor(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	if !pv.cur.visible {
		t.Fatal("a live focused pane has no cursor")
	}
	m.mu.Lock()
	m.panes[0].Exited, m.panes[0].ExitErr = true, "exit 1"
	m.mu.Unlock()
	pv.sync(context.Background())
	out := ansi.Strip(pv.render())
	if pv.cur.visible {
		t.Fatal("an exited pane still carries the terminal cursor")
	}
	if !strings.Contains(out, "EXITED") || !strings.Contains(out, "exit 1") {
		t.Fatalf("an exited pane does not say why:\n%s", out)
	}
}

// ---------------------------------------------------------------- key routing

// TestPrefixThenAnUnboundKeyGivesTheKeyboardBack. The prefix is not sticky: one
// keystroke, then out. A prefix mode that stayed open after a typo would eat the
// next thing the user typed into the agent.
func TestPrefixThenAnUnboundKeyGivesTheKeyboardBack(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()

	pv.key(keyPress(input.DefaultPrefix))
	if pv.mode() != input.ModeCommand {
		t.Fatalf("the prefix did not open command mode (mode %v)", pv.mode())
	}
	pv.key(keyPress("Q")) // bound to nothing in command mode
	if pv.mode() != input.ModePassthrough {
		t.Fatalf("an unbound key left the console in %v", pv.mode())
	}
	if n := len(m.fake("a").Keys); n != 0 {
		t.Fatalf("an unbound command-mode key was forwarded to the agent (%d keys)", n)
	}
	pv.key(keyPress("y"))
	if n := len(m.fake("a").Keys); n != 1 {
		t.Fatalf("the key after the typo did not reach the agent (%d keys)", n)
	}
}

// TestPrefixTwiceSendsThePrefixToTheAgent: hv claims exactly one key, and this
// is how the user gets even that one back. Without it ctrl+] would be
// permanently unavailable inside the pane.
func TestPrefixTwiceSendsThePrefixToTheAgent(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress(input.DefaultPrefix))
	keys := m.fake("a").Keys
	if len(keys) != 1 {
		t.Fatalf("the agent got %d keys, want the prefix once: %+v", len(keys), keys)
	}
	if got := input.ChordOf(keys[0]).String(); got != input.DefaultPrefix {
		t.Fatalf("the agent got %q, want %q", got, input.DefaultPrefix)
	}
	if pv.mode() != input.ModePassthrough {
		t.Fatalf("sending the prefix literally left the console in %v", pv.mode())
	}
}

// TestCommandModeIsVisibleInTheStatusBar. There is no prefix timeout: command
// mode waits forever for its one key. That is only safe because the status bar
// says the next keystroke is hv's and not the agent's; internal/input's
// Dispatcher doc calls that out as load-bearing.
func TestCommandModeIsVisibleInTheStatusBar(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	before := ansi.Strip(pv.render())
	if !strings.Contains(before, "typing into demo") {
		t.Fatalf("the status bar does not name the input mode:\n%s", before)
	}
	pv.key(keyPress(input.DefaultPrefix))
	after := ansi.Strip(pv.render())
	if !strings.Contains(after, "COMMAND") {
		t.Fatalf("command mode is invisible, so a waiting prefix is a silent trap:\n%s", after)
	}
}

// TestEveryKeyClaudeCodeNeedsReachesTheAgent is the passthrough promise, spelled
// out key by key rather than by sampling. Any one of these being swallowed is a
// user who cannot interrupt, cannot answer a prompt, or cannot escape a menu.
func TestEveryKeyClaudeCodeNeedsReachesTheAgent(t *testing.T) {
	want := []string{
		"ctrl+c", "ctrl+d", "ctrl+g", "ctrl+r", "ctrl+l", "ctrl+u", "ctrl+w",
		"shift+tab", "tab", "esc", "enter", "backspace",
		"up", "down", "left", "right", "home", "end", "pgup", "pgdown",
		"q", "x", "z", "n", "p", "w", "d", "?", "|", "-", "[", "]", "1", "9",
	}
	for _, k := range want {
		m := newFakeManager(t, 1, 80, 25)
		pv := openView(t, m, 80, 25)
		pv.render()
		pv.key(keyPress(k))
		keys := m.fake("a").Keys
		if len(keys) != 1 {
			t.Fatalf("%q: the agent got %d keys, want 1", k, len(keys))
		}
		if got := input.ChordOf(keys[0]).String(); got != k {
			t.Fatalf("%q arrived at the agent as %q", k, got)
		}
		if len(m.closed)+len(m.splits)+len(m.zooms) != 0 {
			t.Fatalf("%q acted on the Manager in passthrough", k)
		}
	}
}

// TestTheHelpOverlayDoesNotEatTheAgentsNextTwoKeys: the overlay swallows the key
// that dismisses it, which is deliberate. It must not swallow the one after.
func TestTheHelpOverlayDoesNotEatTheAgentsNextTwoKeys(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress("?"))
	pv.key(keyPress("a")) // dismisses
	pv.key(keyPress("b")) // must reach the agent
	keys := m.fake("a").Keys
	if len(keys) != 1 {
		t.Fatalf("the agent got %d keys after dismissing help, want 1: %+v", len(keys), keys)
	}
	if got := input.ChordOf(keys[0]).String(); got != "b" {
		t.Fatalf("the agent got %q, want \"b\"", got)
	}
}

// TestOutputWhileHelpIsUpIsNotLost: the help overlay skips the paint pass, so
// nothing drains the backends' damage while it is up. If the view then repainted
// incrementally the agent's output would be on screen nowhere.
func TestOutputWhileHelpIsUpIsNotLost(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress("?"))
	pv.render() // help frame; no paint pass
	writeRow(m.fake("a"), 1, "output during help")
	pv.render()
	pv.key(keyPress("esc")) // dismiss
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "output during help") {
		t.Fatalf("output produced while help was up never reached the screen:\n%s", out)
	}
}

// ---------------------------------------------------------------- paste

// TestPasteGoesThroughTheSanitiserWhateverModeTheUserIsIn. The multi-line paste
// gate is this project's permanent one. Command mode and copy mode must not open
// a second path to the backend, and nothing may reach Manager.Write (the fake
// errors if it does).
func TestPasteGoesThroughTheSanitiserWhateverModeTheUserIsIn(t *testing.T) {
	for _, pre := range []string{"", input.DefaultPrefix} {
		m := newFakeManager(t, 1, 80, 25)
		pv := openView(t, m, 80, 25)
		pv.render()
		if pre != "" {
			pv.key(keyPress(pre))
		}
		pv.paste("one\ntwo\x1b[201~three\n")
		f := m.fake("a")
		if len(f.Pastes) != 1 {
			t.Fatalf("prefix=%q: %d calls to Paste, want exactly 1", pre, len(f.Pastes))
		}
		got := string(f.Pastes[0])
		if strings.Contains(got, "\x1b[201~") || strings.Contains(got, "\x9b201~") {
			t.Fatalf("prefix=%q: an end marker survived into the payload: %q", pre, got)
		}
		if !strings.Contains(got, "one") || !strings.Contains(got, "three") {
			t.Fatalf("prefix=%q: the paste lost text: %q", pre, got)
		}
		if n := strings.Count(got, "\n"); n != 2 {
			t.Fatalf("prefix=%q: %d newlines in the payload, want 2 (one unsubmitted prompt): %q", pre, n, got)
		}
		if len(f.Written) != 0 {
			t.Fatalf("prefix=%q: paste bypassed the backend's sanitiser via Write", pre)
		}
	}
}

// TestPasteIntoTheInboxTextBoxesIsNotDropped is the fix for defect 6.
//
// model.Update routed tea.PasteMsg only in modePanes and dropped it everywhere
// else, so pasting a path into the new-session prompt or a name into the filter
// did nothing at all — with no message, which reads as a broken terminal.
func TestPasteIntoTheInboxTextBoxesIsNotDropped(t *testing.T) {
	m := renderModel(80, 24)
	m.annotator = nil

	m.mode = modeFilter
	m.Update(tea.PasteMsg{Content: "over"})
	if m.filter != "over" {
		t.Fatalf("paste into the filter gave %q", m.filter)
	}

	m.mode, m.prompt = modePrompt, ""
	m.Update(tea.PasteMsg{Content: "/home/me/project"})
	if m.prompt != "/home/me/project" {
		t.Fatalf("paste into the new-session prompt gave %q", m.prompt)
	}

	// A paste is one insertion, not a submit: newlines must not accept the box.
	m.Update(tea.PasteMsg{Content: "a\nb"})
	if m.mode != modePrompt {
		t.Fatalf("a multi-line paste submitted the prompt (mode %v)", m.mode)
	}
	if strings.Contains(m.prompt, "\n") {
		t.Fatalf("a newline reached the one-line prompt: %q", m.prompt)
	}
}

// ---------------------------------------------------------------- rendering

// TestWideClustersAndJoinersSurviveARoundTrip: a zero-width joiner sequence is
// ONE cell cluster of width 2. Painting its continuation column, or splitting
// the cluster, shifts the rest of the row and tears the next pane's border off.
func TestWideClustersAndJoinersSurviveARoundTrip(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")
	// A family emoji (ZWJ sequence), a CJK rune, and a combining-mark cluster.
	f.SetCell(0, 0, pane.Cell{Content: "\U0001F469\u200D\U0001F4BB", Width: 2})
	f.SetCell(1, 0, pane.Cell{Width: 0})
	f.SetCell(2, 0, pane.Cell{Content: "日", Width: 2})
	f.SetCell(3, 0, pane.Cell{Width: 0})
	f.SetCell(4, 0, pane.Cell{Content: "e\u0301", Width: 1})

	rows := screenLines(pv.render())
	for i, l := range rows {
		if got := ansi.StringWidth(l); got != 80 {
			t.Fatalf("row %d is %d cells wide, want 80: %q", i, got, l)
		}
	}
	s, _ := pv.slot("a")
	line := rows[s.content.Y]
	if !strings.Contains(line, "\U0001F469\u200D\U0001F4BB") {
		t.Fatalf("the ZWJ cluster was broken up: %q", line)
	}
	if !strings.Contains(line, "日") || !strings.Contains(line, "e\u0301") {
		t.Fatalf("a cluster was dropped: %q", line)
	}
}

// TestDamageStartingOnAContinuationColumnRepaintsTheWholeCluster: a backend may
// damage only the right half of a wide cluster. Repainting from there alone
// leaves half a glyph, which is the classic one-column tear.
func TestDamageStartingOnAContinuationColumnRepaintsTheWholeCluster(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")
	f.SetCell(4, 0, pane.Cell{Content: "日", Width: 2})
	f.SetCell(5, 0, pane.Cell{Width: 0})
	pv.render()
	f.Damage() // drain, then damage only the continuation column
	f.SetCell(5, 0, pane.Cell{Width: 0})
	s, _ := pv.slot("a")
	rows := screenLines(pv.render())
	line := rows[s.content.Y]
	if !strings.Contains(line, "日") {
		t.Fatalf("the wide cluster was torn by a continuation-only damage region: %q", line)
	}
	if got := ansi.StringWidth(line); got != 80 {
		t.Fatalf("row is %d cells wide, want 80: %q", got, line)
	}
}

// TestADroppedDamageRegionWouldPaintAStaleRectangle: the view drains Damage() in
// the full-repaint branch precisely so the next incremental frame is not told to
// repaint what it already painted. Draining without painting is the inverse bug
// and leaves a rectangle that never updates again, so this asserts the content
// of a region damaged in the same tick as a full repaint survives.
func TestADroppedDamageRegionWouldPaintAStaleRectangle(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	writeRow(m.fake("a"), 0, "first")
	pv.full = true // a resize or focus change in the same tick
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "first") {
		t.Fatalf("a full repaint dropped the damage of the same tick:\n%s", out)
	}
	writeRow(m.fake("a"), 1, "second")
	out = ansi.Strip(pv.render())
	if !strings.Contains(out, "second") {
		t.Fatalf("the incremental frame after a full repaint painted nothing:\n%s", out)
	}
}

// TestAltScreenPaneRendersFromTheGrid: an agent in the alt screen (a pager, a
// full-screen TUI) is still just a grid to the view. The flag must not change
// what is painted; if it ever does, the pane goes blank the moment Claude Code
// opens its diff viewer.
func TestAltScreenPaneRendersFromTheGrid(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")
	f.SetAltScreen(true)
	writeRow(f, 0, "alt screen content")
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "alt screen content") {
		t.Fatalf("an alt-screen pane painted nothing:\n%s", out)
	}
}

// TestCursorOffTheEndOfTheContentRectangleIsNotDrawn: a backend bigger than its
// rectangle can put its cursor outside the painted area. Drawing it there means
// a reversed cell inside the neighbouring pane.
func TestCursorOffTheEndOfTheContentRectangleIsNotDrawn(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()
	s, _ := pv.slot("a")
	f := m.fake("a")
	if err := f.Resize(s.content.Width+20, s.content.Height+5); err != nil {
		t.Fatal(err)
	}
	f.SetCursor(pane.Cursor{X: s.content.Width + 10, Y: s.content.Height + 2})
	pv.render()
	if pv.cur.visible {
		t.Fatalf("cursor %+v drawn outside the pane's content rectangle %+v", pv.cur, s.content)
	}
}

// ---------------------------------------------------------------- geometry

// TestRectanglesTileExactlyAtAwkwardSizes. Overlapping rectangles mean one pane
// painting over another; a gap means a column of garbage between them. Odd
// widths and prime heights are where an off-by-one divider shows up.
func TestRectanglesTileExactlyAtAwkwardSizes(t *testing.T) {
	for _, n := range []int{1, 2, 3, 5, 8} {
		for _, wh := range [][2]int{{80, 25}, {81, 24}, {37, 13}, {120, 40}, {17, 7}} {
			w, h := wh[0], wh[1]
			m := newFakeManager(t, n, w, h)
			pv := openView(t, m, w, h)
			pv.render()
			if !pv.fits() {
				continue // the honest "too small" screen, asserted elsewhere
			}
			covered := map[[2]int]session.PaneID{}
			for _, s := range pv.slots {
				for y := s.outer.Y; y < s.outer.Y+s.outer.Height; y++ {
					for x := s.outer.X; x < s.outer.X+s.outer.Width; x++ {
						if prev, dup := covered[[2]int{x, y}]; dup {
							t.Fatalf("%d panes at %dx%d: %s and %s both own cell %d,%d",
								n, w, h, prev, s.id, x, y)
						}
						covered[[2]int{x, y}] = s.id
						if x >= w || y >= h-1 {
							t.Fatalf("%d panes at %dx%d: pane %s covers %d,%d, outside the %dx%d body",
								n, w, h, s.id, x, y, w, h-1)
						}
					}
				}
			}
			if len(covered) != w*(h-1) {
				t.Fatalf("%d panes at %dx%d: %d of %d body cells are owned by no pane",
					n, w, h, w*(h-1)-len(covered), w*(h-1))
			}
		}
	}
}

// TestEveryFrameIsExactlyTheViewportAtAwkwardSizes: bubbletea writes the frame
// as-is, so a row that is one cell too wide wraps and shifts everything below it
// for the rest of the session.
func TestEveryFrameIsExactlyTheViewportAtAwkwardSizes(t *testing.T) {
	for _, n := range []int{0, 1, 2, 4} {
		for _, wh := range [][2]int{{80, 25}, {1, 1}, {3, 2}, {8, 4}, {9, 5}, {200, 60}, {41, 11}} {
			w, h := wh[0], wh[1]
			m := newFakeManager(t, n, 80, 25)
			pv := openView(t, m, w, h)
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

// TestOnePaneIsNeverLabelledProvisional: "provisional layout" is the view
// admitting it guessed the arrangement. One pane is the whole container under
// every tiling, so saying so there would be crying wolf — and a user who learns
// to ignore the label will ignore it when it matters.
func TestOnePaneIsNeverLabelledProvisional(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	m.geomErr = errors.New("no geometry here")
	pv := openView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	if strings.Contains(out, "provisional") {
		t.Fatalf("a single pane was labelled provisional:\n%s", out)
	}
}

// TestZoomIsReportedToTheManagerAsAToggle: the view infers zoom from the fact
// that one pane of several is visible. Pressing the key twice must zoom then
// unzoom, or the user is stuck in a zoomed pane with a key that looks bound.
func TestZoomIsReportedToTheManagerAsAToggle(t *testing.T) {
	m := newFakeManager(t, 3, 80, 25)
	pv := openView(t, m, 80, 25)
	pv.render()

	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("z"))
	runCmd(t, cmd)
	pv.sync(context.Background())
	pv.render()
	if len(pv.slots) != 1 {
		t.Fatalf("zoom did not hide the other panes (%d slots)", len(pv.slots))
	}

	pv.key(keyPress(input.DefaultPrefix))
	_, cmd = pv.key(keyPress("z"))
	runCmd(t, cmd)
	pv.sync(context.Background())
	pv.render()
	if len(pv.slots) != 3 {
		t.Fatalf("the second zoom press did not unzoom (%d slots)", len(pv.slots))
	}
	if len(m.zooms) != 2 || m.zooms[0] != true || m.zooms[1] != false {
		t.Fatalf("zoom was reported as %+v, want [true false]", m.zooms)
	}
}

// TestAFramelessPaneInAMultiPaneLayoutIsRefused is the fix for defect 7.
//
// borderInset drops the frame rather than the pane when a rectangle is under 3
// cells, which is right for a single pane: the content is still unambiguous
// without a box around it. With more than one pane it is not — the frame is the
// only boundary between two panes and the only carrier of which one has focus.
// Before the fix a 4-pane layout at 10x6 painted two framed panes and two blank
// 2x2 rectangles with nothing to tell them apart and no way to find the
// keyboard, and reported nothing wrong.
func TestAFramelessPaneInAMultiPaneLayoutIsRefused(t *testing.T) {
	m := newFakeManager(t, 4, 80, 25)
	pv := openView(t, m, 34, 6)
	pv.render() // fits() is only meaningful once a paint built the slot table
	out := ansi.Strip(pv.render())
	if pv.fits() {
		t.Fatalf("a layout with frameless panes claimed to fit:\n%s", out)
	}
	if !strings.Contains(out, "too small") {
		t.Fatalf("a layout that cannot fit did not say so:\n%s", out)
	}
	if strings.ContainsAny(out, "┏┌━─┃│") {
		t.Fatalf("borders were painted on the too-small screen:\n%s", out)
	}
	// And the escape hatch is named, with the prefix the user actually has.
	msg := strings.Join(pv.tooSmallLines(), " ")
	if !strings.Contains(msg, "zoom") || !strings.Contains(msg, "ctrl+]") {
		t.Fatalf("the too-small screen does not name the way out: %q", msg)
	}
}

// TestASinglePaneStillLosesItsFrameRatherThanThePane: the other half of the
// trade above. One pane in a 2-column terminal is unambiguous without a box, so
// refusing to paint it would be the worse answer.
func TestASinglePaneStillLosesItsFrameRatherThanThePane(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 12, 5)
	pv.render()
	s, ok := pv.slot("a")
	if !ok {
		t.Fatal("the only pane has no slot")
	}
	if s.content != s.outer {
		t.Skip("this terminal is wide enough for a frame; nothing to assert")
	}
	if !pv.fits() {
		t.Fatal("a single frameless pane was refused; losing the frame beats losing the pane")
	}
}

// TestAnOrphanedContinuationCellNeverShortensARow is the fix for defect 8.
//
// A continuation column emits nothing, because the wide cluster to its left
// already occupies both cells. If that cluster is replaced by a narrow one and
// the backend damages only the cluster's own column — which [pane.Region]
// forbids, but which a backend can do — the continuation is left orphaned and
// the row serialises one cell short. bubbletea writes the frame as-is, so a
// short row wraps and shifts every row below it for the rest of the session:
// one backend's one-cell bug became a corrupt screen. Before the fix this test
// reported a 79-cell row.
func TestAnOrphanedContinuationCellNeverShortensARow(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	f := m.fake("a")
	f.SetCell(4, 0, pane.Cell{Content: "日", Width: 2})
	f.SetCell(5, 0, pane.Cell{Width: 0})
	pv.render()
	// The under-reporting backend: the cluster becomes narrow, and only its own
	// column is damaged.
	f.SetCell(4, 0, pane.Cell{Content: "a", Width: 1})
	rows := screenLines(pv.render())
	for i, l := range rows {
		if got := ansi.StringWidth(l); got != 80 {
			t.Fatalf("row %d is %d cells wide, want 80: %q", i, got, l)
		}
	}
}

// TestTheRepaintTickNeverResizesTheManager is defect-hunt item 6's other half.
//
// reportSize must not spam: a Manager that is told its viewport 30 times a
// second re-tiles the layout and SIGWINCHes every PTY 30 times a second, which
// makes every agent in the session repaint continuously and is indistinguishable
// from hv being broken. Resize belongs to a real size change and nothing else.
func TestTheRepaintTickNeverResizesTheManager(t *testing.T) {
	mgr := newFakeManager(t, 2, 80, 25)
	m := newModel(Options{Manager: mgr, Client: "test"})
	m.annotator = nil
	m.width, m.height = 80, 25
	m.enterPanes(mgr.id)

	// One real resize, then a tick storm.
	_, cmd := m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	runCmd(t, cmd)
	for i := 0; i < 200; i++ {
		// The Cmd a tick returns is only the next tick, and running it here
		// would sleep out the frame interval 200 times.
		m.Update(paneTickMsg(time.Now()))
		m.render()
	}
	mgr.mu.Lock()
	n := len(mgr.resizes)
	mgr.mu.Unlock()
	if n != 1 {
		t.Fatalf("the Manager was resized %d times for one size change", n)
	}
}

// TestASecondWindowSizeMsgAtTheSameSizeStillReportsOnce guards the other
// direction: bubbletea re-sends the window size on resume, and reporting it
// again is harmless only because it is the same number. What must not happen is
// the reported number drifting between two reports at one terminal size.
func TestASecondWindowSizeMsgAtTheSameSizeStillReportsOnce(t *testing.T) {
	mgr := newFakeManager(t, 2, 80, 25)
	m := newModel(Options{Manager: mgr, Client: "test"})
	m.annotator = nil
	m.width, m.height = 80, 25
	m.enterPanes(mgr.id)
	m.render()

	for i := 0; i < 3; i++ {
		_, cmd := m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
		runCmd(t, cmd)
		m.render()
	}
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	for i, r := range mgr.resizes {
		if r != mgr.resizes[0] {
			t.Fatalf("report %d was %+v, report 0 was %+v: the size drifted at a fixed terminal size",
				i, r, mgr.resizes[0])
		}
	}
}
