package ui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/pane"
)

// cellRow builds a row from text, giving a wide rune two columns (the rune and
// a zero-width continuation cell), as the backend stores it.
func cellRow(s string) pane.Row {
	var cells []pane.Cell
	for _, r := range s {
		if displayWidth(string(r)) == 2 {
			cells = append(cells, pane.Cell{Content: string(r), Width: 2}, pane.Cell{})
			continue
		}
		cells = append(cells, pane.Cell{Content: string(r), Width: 1})
	}
	return pane.RowFromCells(cells)
}

func cellRows(lines ...string) []pane.Row {
	out := make([]pane.Row, len(lines))
	for i, l := range lines {
		out[i] = cellRow(l)
	}
	return out
}

// copyModeOn opens copy mode on a one-pane view and installs snap as the
// history it fetched, the way the Update loop does.
func copyModeOn(t *testing.T, snap *pane.Snapshot) *paneView {
	t.Helper()
	m := newFakeManager(t, 1, 80, 12)
	pv := openView(t, m, 80, 12)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	pv.key(keyPress("["))
	if pv.copy == nil || pv.mode() != input.ModeCopy {
		t.Fatalf("prefix [ did not open copy mode (mode %v)", pv.mode())
	}
	pv.setScroll(scrollFromSnapshot(pv.sid, pv.copy.pane, snap))
	return pv
}

// typeKeys presses each rune as its own key.
func typeKeys(pv *paneView, s string) {
	for _, r := range s {
		k := string(r)
		if r == ' ' {
			k = "space"
		}
		pv.key(keyPress(k))
	}
}

func find(pv *paneView, lead, pattern string) {
	pv.key(keyPress(lead))
	typeKeys(pv, pattern)
	pv.key(keyPress("enter"))
}

// history is n lines "line NNN", with marked lines replaced by their text.
func history(n int, marked map[int]string) []pane.Row {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %03d", i)
		if s, ok := marked[i]; ok {
			lines[i] = s
		}
	}
	return cellRows(lines...)
}

func frameText(pv *paneView) string { return ansi.Strip(pv.render()) }

func TestScrollSearchFindsHistoryAndScrollsToIt(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 3,
		Scrollback: history(300, map[int]string{40: "the needle is here"}),
		Grid:       cellRows("prompt>", "", "")}
	pv := copyModeOn(t, snap)
	if strings.Contains(frameText(pv), "needle") {
		t.Fatal("test setup: the match is already on screen before searching")
	}
	find(pv, "?", "needle")
	if pv.copy.cur != 40 {
		t.Fatalf("cursor on line %d after the search, want 40", pv.copy.cur)
	}
	out := frameText(pv)
	if !strings.Contains(out, "the needle is here") {
		t.Fatalf("the match was not scrolled into view:\n%s", out)
	}
	if !strings.Contains(out, `"needle" 1 of 1`) {
		t.Fatalf("the status row does not count the match:\n%s", out)
	}
	if pv.mode() != input.ModeCopy || pv.copy == nil {
		t.Fatal("a search left copy mode")
	}
}

func TestScrollSearchStepsWithNAndWraps(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 1,
		Scrollback: history(200, map[int]string{10: "hit a", 100: "hit b", 150: "hit c"}),
		Grid:       cellRows("end")}
	pv := copyModeOn(t, snap)
	sv := pv.copy

	// ? from the bottom: the newest hit first, then n goes on towards older.
	find(pv, "?", "hit")
	for _, want := range []int{150} {
		if sv.cur != want {
			t.Fatalf("? landed on %d, want %d", sv.cur, want)
		}
	}
	for _, want := range []int{100, 10, 150} {
		pv.key(keyPress("n"))
		if sv.cur != want {
			t.Fatalf("n after ? went to %d, want %d", sv.cur, want)
		}
	}
	if !strings.Contains(frameText(pv), "wrapped to the newest match") {
		t.Fatalf("wrapping was silent:\n%s", frameText(pv))
	}
	pv.key(keyPress("N"))
	if sv.cur != 10 {
		t.Fatalf("N after ? went to %d, want 10 (back the other way)", sv.cur)
	}

	// / searches towards the newest line from the cursor.
	pv.key(keyPress("g"))
	find(pv, "/", "hit")
	if sv.cur != 10 {
		t.Fatalf("/ from the top landed on %d, want 10", sv.cur)
	}
	pv.key(keyPress("n"))
	if sv.cur != 100 {
		t.Fatalf("n after / went to %d, want 100", sv.cur)
	}
	pv.key(keyPress("N"))
	if sv.cur != 10 {
		t.Fatalf("N after / went to %d, want 10", sv.cur)
	}

	// Enter on an empty prompt repeats the last pattern.
	pv.key(keyPress("G"))
	find(pv, "?", "")
	if sv.cur != 150 {
		t.Fatalf("an empty ? did not repeat the search: cursor %d", sv.cur)
	}
}

func TestScrollSearchSmartCase(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 2, Grid: cellRows("Error one", "error two")}
	pv := copyModeOn(t, snap)
	find(pv, "?", "error")
	if n := len(pv.copy.find.matches); n != 2 {
		t.Fatalf("lower-case pattern matched %d lines, want 2", n)
	}
	find(pv, "?", "Error")
	if n := len(pv.copy.find.matches); n != 1 || pv.copy.cur != 0 {
		t.Fatalf("mixed-case pattern: %d matches, cursor %d; want 1 on line 0", n, pv.copy.cur)
	}
}

func TestScrollSearchLiteralByDefaultRegexOnCtrlR(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 1, Grid: cellRows("needle")}
	pv := copyModeOn(t, snap)
	find(pv, "?", "ne.dle")
	if n := len(pv.copy.find.matches); n != 0 {
		t.Fatalf("a literal search treated . as a wildcard (%d matches)", n)
	}
	if !strings.Contains(frameText(pv), "no match for ne.dle") {
		t.Fatalf("no-match is not reported:\n%s", frameText(pv))
	}
	pv.key(keyPress("?"))
	pv.key(keyPress("ctrl+r"))
	if !strings.Contains(frameText(pv), "?(regex) ") {
		t.Fatalf("the prompt does not say it is a regex:\n%s", frameText(pv))
	}
	typeKeys(pv, "ne.dle")
	pv.key(keyPress("enter"))
	if n := len(pv.copy.find.matches); n != 1 {
		t.Fatalf("regex search: %d matches, want 1", n)
	}
	find(pv, "?", "(")
	if !strings.Contains(frameText(pv), "bad pattern") {
		t.Fatalf("a broken regex is not reported:\n%s", frameText(pv))
	}
}

// Every match on screen is marked, the current one differently, and the marks
// cover exactly the matched cells.
func TestScrollSearchHighlightsInTheFrame(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 3, Grid: cellRows("a needle here", "plain", "and needle there")}
	pv := copyModeOn(t, snap)
	find(pv, "?", "needle")
	frame := pv.render()
	if pv.copy.cur != 2 {
		t.Fatalf("cursor %d, want 2", pv.copy.cur)
	}
	if !strings.Contains(frame, styFindCur.Render("needle")) {
		t.Fatalf("the current match is not marked:\n%q", frame)
	}
	if !strings.Contains(frame, styFindHit.Render("needle")) {
		t.Fatalf("the other match is not marked:\n%q", frame)
	}
	if strings.Contains(frame, styFindHit.Render("needle ")) || strings.Contains(frame, styFindCur.Render("needle ")) {
		t.Fatal("the mark spilled past the match")
	}
	// Underline is part of both marks, so colour is not the only signal.
	if !strings.Contains(styFindHit.Render("x"), "4") {
		t.Fatal("hit style has no underline")
	}
	for _, l := range screenLines(frame)[:3] {
		if w := displayWidth(l); w != 80 && w != 78 {
			t.Fatalf("a marked row is %d cells wide: %q", w, l)
		}
	}
}

func TestScrollSearchWideCells(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 1, Grid: cellRows("日本語 needle 終")}
	pv := copyModeOn(t, snap)
	if pv.copy.lines[0] != "日本語 needle 終" {
		t.Fatalf("a CJK line reads %q: the continuation cells became spaces", pv.copy.lines[0])
	}
	find(pv, "?", "needle")
	m := pv.copy.find.matches
	if len(m) != 1 || m[0].Col != 7 || m[0].EndCol != 13 {
		t.Fatalf("match after wide cells: %+v, want cols 7-13", m)
	}
	frame := pv.render()
	if !strings.Contains(frame, styFindCur.Render("needle")) {
		t.Fatalf("the match after wide cells is not marked:\n%q", frame)
	}
	if got := strings.TrimRight(screenLines(frame)[0], " "); got != "日本語 needle 終" {
		t.Fatalf("the marked CJK row reads %q", got)
	}
	find(pv, "?", "本語")
	if !strings.Contains(pv.render(), styFindCur.Render("本語")) {
		t.Fatal("a match on wide cells is not marked")
	}
}

func TestScrollSearchAcrossAWrap(t *testing.T) {
	a := cellRow(strings.Repeat("x", 75) + "nee")
	a.Wrapped = true
	snap := &pane.Snapshot{Cols: 78, Rows: 2, Grid: []pane.Row{a, cellRow("dle done")}}
	pv := copyModeOn(t, snap)
	find(pv, "?", "needle")
	m := pv.copy.find.matches
	if len(m) != 1 || m[0].Line != 0 || m[0].EndLine != 1 || m[0].Col != 75 || m[0].EndCol != 3 {
		t.Fatalf("wrapped match: %+v", m)
	}
	frame := pv.render()
	if !strings.Contains(frame, styFindCur.Render("nee")) || !strings.Contains(frame, styFindCur.Render("dle")) {
		t.Fatalf("both halves of a wrapped match must be marked:\n%q", frame)
	}
}

func TestScrollSearchPromptKeysStayInThePrompt(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 1, Grid: cellRows("quiet")}
	pv := copyModeOn(t, snap)
	pv.key(keyPress("?"))
	typeKeys(pv, "qyj") // copy-mode keys: q leaves, y copies, j moves
	if pv.copy == nil || pv.mode() != input.ModeCopy {
		t.Fatal("a key typed into the prompt acted as a copy-mode key")
	}
	if got := string(pv.copy.find.input); got != "qyj" {
		t.Fatalf("prompt holds %q", got)
	}
	pv.key(keyPress("backspace"))
	if got := string(pv.copy.find.input); got != "qy" {
		t.Fatalf("backspace: prompt holds %q", got)
	}
	pv.key(keyPress("esc"))
	if pv.copy == nil || pv.mode() != input.ModeCopy || pv.copy.findOpen() {
		t.Fatal("esc in the prompt must close the prompt and stay in copy mode")
	}
	pv.key(keyPress("esc"))
	if pv.copy != nil {
		t.Fatal("esc after the prompt closed must leave copy mode as before")
	}
}

func TestScrollSearchNWithoutASearch(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 1, Grid: cellRows("x")}
	pv := copyModeOn(t, snap)
	pv.key(keyPress("n"))
	if !strings.Contains(frameText(pv), "no search yet") {
		t.Fatalf("n with no search says nothing:\n%s", frameText(pv))
	}
}

// An alt-screen frame is shown in copy mode but never searched.
func TestScrollSearchSkipsTheAltScreen(t *testing.T) {
	snap := &pane.Snapshot{Cols: 78, Rows: 1, AltScreen: true, Grid: cellRows("needle on the alt screen")}
	pv := copyModeOn(t, snap)
	find(pv, "?", "needle")
	if n := len(pv.copy.find.matches); n != 0 {
		t.Fatalf("the alt-screen frame was searched: %d matches", n)
	}
	if !strings.Contains(frameText(pv), "alt screen is not searched") {
		t.Fatalf("the reason is not given:\n%s", frameText(pv))
	}
}

// The whole path: a pane's real snapshot through the Manager, then a search.
func TestScrollSearchThroughTheManager(t *testing.T) {
	m := newFakeManager(t, 1, 80, 12)
	m.snapshots = true
	writeRow(m.fake("a"), 0, "first row")
	writeRow(m.fake("a"), 2, "the needle row")
	pv := openView(t, m, 80, 12)
	pv.render()
	pv.key(keyPress(input.DefaultPrefix))
	_, cmd := pv.key(keyPress("["))
	if cmd == nil {
		t.Fatal("copy mode fetched nothing")
	}
	msg, ok := cmd().(scrollMsg)
	if !ok || msg.err != nil {
		t.Fatalf("snapshot fetch: %#v", msg)
	}
	pv.setScroll(msg)
	find(pv, "?", "needle")
	if pv.copy.cur != 2 || !strings.Contains(pv.render(), styFindCur.Render("needle")) {
		t.Fatalf("search over a fetched snapshot: cursor %d\n%s", pv.copy.cur, frameText(pv))
	}
}
