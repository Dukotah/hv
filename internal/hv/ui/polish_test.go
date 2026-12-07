package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/rank"
)

// promptName is a real session name from this machine: `claude --bg "<prompt>"`
// names the session after the whole prompt. 140 characters in a Name column.
const promptName = "Use the AskUserQuestion tool to ask me whether I prefer the color red or blue. " +
	"Ask only that one question and wait for my answer. Do nothing else."

func TestTruncateMeasuresCells(t *testing.T) {
	tests := []struct {
		name string
		in   string
		w    int
		want string
	}{
		{"fits untouched", "crm", 10, "crm"},
		{"exact fit keeps every rune", "exactly10!", 10, "exactly10!"},
		{"ascii cut", "truncate me", 5, "trun…"},
		{"one cell is just the marker", "xyz", 1, "…"},
		{"zero cells is nothing", "xyz", 0, ""},
		{"negative width is nothing", "xyz", -4, ""},
		// Wide: each of these runes is two cells, so a 6-cell budget holds two
		// runes plus the one-cell ellipsis. A rune-counting cutter would keep
		// five runes here and overflow the column to ten cells.
		{"wide cjk counts two cells each", "日本語のとても長い名前", 6, "日本…"},
		{"wide cjk that fits", "日本語", 6, "日本語"},
		{"mixed width", "bg日本語test", 7, "bg日本…"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncate(tc.in, tc.w)
			if got != tc.want {
				t.Fatalf("truncate(%q,%d) = %q, want %q", tc.in, tc.w, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("truncate(%q,%d) cut mid-rune: %q", tc.in, tc.w, got)
			}
			if w := displayWidth(got); tc.w > 0 && w > tc.w {
				t.Fatalf("truncate(%q,%d) is %d cells wide", tc.in, tc.w, w)
			}
		})
	}
}

func TestTruncateLongPromptNameNeverExceedsBudget(t *testing.T) {
	for w := 1; w <= 60; w++ {
		got := truncate(promptName, w)
		if displayWidth(got) > w {
			t.Fatalf("w=%d: %d cells: %q", w, displayWidth(got), got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("w=%d cut mid-rune", w)
		}
	}
}

func TestPadRightMeasuresCells(t *testing.T) {
	if got := padRight("日本", 6); displayWidth(got) != 6 {
		t.Fatalf("padRight(\"日本\",6) is %d cells: %q", displayWidth(got), got)
	}
	if got := padRight("abc", 2); got != "abc" {
		t.Fatalf("padRight must not shorten: %q", got)
	}
}

// renderModel is a model with one blocked and one working session, sized.
func renderModel(width, height int) *model {
	m := newModel(Options{})
	m.items = []rank.Item{
		item("2d3a7dbf", promptName, "/home/u/overseer-hv", rank.BucketBlocked),
		item("b", "quiet-worker", "/home/u/crm", rank.BucketWorking),
	}
	m.items[0].Why = "blocked on a question"
	m.items[1].Why = "working for 3m"
	m.items[1].Session.Kind = fleet.KindInteractive
	m.counts = map[rank.Bucket]int{rank.BucketBlocked: 1, rank.BucketWorking: 1}
	m.focusID = "2d3a7dbf"
	m.lastOK = time.Now()
	m.width, m.height = width, height
	return m
}

// TestEveryRenderedLineFitsTheWidth is the layout guarantee the 140-character
// session name broke: a line wider than the terminal wraps, and a wrapped list
// row pushes the footer off the bottom of the screen.
func TestEveryRenderedLineFitsTheWidth(t *testing.T) {
	sizes := [][2]int{{1, 1}, {20, 8}, {34, 6}, {40, 10}, {80, 24}, {90, 30}, {120, 40}, {200, 50}}
	modes := []mode{modeList, modeFilter, modePrompt, modeHelp}
	for _, sz := range sizes {
		for _, md := range modes {
			m := renderModel(sz[0], sz[1])
			m.mode = md
			if md == modeFilter {
				m.filter = "q"
			}
			if md == modePrompt {
				m.prompt = "go fix the thing and then tell me about it at length"
			}
			out := m.render()
			if out == "" {
				t.Fatalf("%v mode %d: blank render", sz, md)
			}
			for i, l := range strings.Split(out, "\n") {
				if w := displayWidth(l); w > sz[0] {
					t.Fatalf("%v mode %d line %d is %d cells wide: %q", sz, md, i, w, ansi.Strip(l))
				}
			}
			if got, want := len(strings.Split(out, "\n")), sz[1]; got != want {
				t.Fatalf("%v mode %d: %d lines, want %d", sz, md, got, want)
			}
		}
	}
}

// The list has to ellipsise the long name, but the full text must still be
// reachable: the detail pane wraps it.
func TestLongNameIsEllipsisedInTheListAndWholeInTheDetailPane(t *testing.T) {
	m := renderModel(140, 30)
	plain := ansi.Strip(m.render())

	if !strings.Contains(plain, "…") {
		t.Fatalf("expected an ellipsis in the list row:\n%s", plain)
	}
	if strings.Contains(plain, promptName) {
		t.Fatal("the whole 140-char name must never be printed on one line")
	}
	// The detail pane wraps it, so the opening and closing words both survive.
	if !strings.Contains(plain, "Use the AskUserQuestion") {
		t.Fatalf("detail pane should start the full name:\n%s", plain)
	}
	// The pane wraps, so the tail arrives on a later line — but it arrives.
	if !strings.Contains(plain, "Do nothing") || !strings.Contains(plain, "else.") {
		t.Fatalf("detail pane should reach the end of the full name:\n%s", plain)
	}
}

// TestBlockedIsLoudWithoutColour strips every escape and checks the hierarchy is
// still there. This is the 16-colour / NO_COLOR / grayscale-screenshot case:
// lipgloss degrades the amber, so the glyphs have to carry it.
func TestBlockedIsLoudWithoutColour(t *testing.T) {
	// 80 columns: below previewWidthFloor, so the list is the whole body and a
	// row line is a row line.
	m := renderModel(80, 20)
	plain := ansi.Strip(m.render())

	var blockedRow, workingRow string
	for _, l := range strings.Split(plain, "\n") {
		switch {
		case strings.Contains(l, "bg · "):
			blockedRow = l
		case strings.Contains(l, "term · "):
			workingRow = l
		}
	}
	if blockedRow == "" || workingRow == "" {
		t.Fatalf("could not find both rows:\n%s", plain)
	}
	if !strings.Contains(blockedRow, "!") {
		t.Fatalf("blocked row needs its alarm glyph: %q", blockedRow)
	}
	if strings.Contains(workingRow, "!") {
		t.Fatalf("working rows must stay quiet: %q", workingRow)
	}
	// The section band and the footer badge both shout, in words, uncoloured.
	if !strings.Contains(plain, "▌ WAITING ON YOU (1)") {
		t.Fatalf("blocked section band missing:\n%s", plain)
	}
	if !strings.Contains(plain, "1 WAITING") {
		t.Fatalf("footer badge missing:\n%s", plain)
	}
	// And a fleet with nothing blocked has none of that loudness.
	calm := newModel(Options{})
	calm.items = []rank.Item{item("b", "quiet", "/home/u/crm", rank.BucketWorking)}
	calm.counts = map[rank.Bucket]int{rank.BucketWorking: 1}
	calm.width, calm.height, calm.lastOK = 120, 20, time.Now()
	calmPlain := ansi.Strip(calm.render())
	if strings.Contains(calmPlain, "WAITING") {
		t.Fatalf("a calm fleet must not shout:\n%s", calmPlain)
	}
}

// TestBlockedBandIsFullWidth: the headline is a band, not a word. If it only
// painted its own text it would not catch a cold glance.
func TestBlockedBandIsFullWidth(t *testing.T) {
	for _, w := range []int{34, 57, 80, 120} {
		got := renderSection(rank.BucketBlocked, 2, w)
		if n := displayWidth(got); n != w {
			t.Fatalf("width %d: band is %d cells", w, n)
		}
		if !strings.Contains(ansi.Strip(got), "WAITING ON YOU (2)") {
			t.Fatalf("width %d: band lost its label: %q", w, ansi.Strip(got))
		}
	}
	// A quiet bucket's header is not a band.
	quiet := renderSection(rank.BucketWorking, 3, 80)
	if displayWidth(quiet) == 80 {
		t.Fatalf("working header should not be painted full width: %q", quiet)
	}
}

func TestEmptyStateExplainsWhichEmptyItIs(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*model)
		want  []string
	}{
		{
			name:  "never scanned yet",
			setup: func(m *model) {},
			want:  []string{"scanning for agent sessions"},
		},
		{
			name: "fleet really is empty",
			setup: func(m *model) {
				m.lastOK = time.Now()
			},
			want: []string{"no agent sessions are running", "nothing is waiting on you", "press n"},
		},
		{
			name: "every source errored",
			setup: func(m *model) {
				m.scanErr = errors.New("claude: exec: \"claude\": executable file not found in $PATH")
			},
			want: []string{"discovery failed", "executable file not found", "claude agents --json --all", "ctrl+r"},
		},
		{
			name: "filter hides everything",
			setup: func(m *model) {
				m.lastOK = time.Now()
				m.items = []rank.Item{item("a", "crm", "/home/u/crm", rank.BucketWorking)}
				m.counts = map[rank.Bucket]int{rank.BucketWorking: 1}
				m.filter = "zzz"
			},
			want: []string{"nothing matches /zzz", "1 session(s) are hidden", "esc"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(Options{})
			m.width, m.height = 100, 20
			tc.setup(m)
			out := ansi.Strip(m.render())
			if strings.TrimSpace(out) == "" {
				t.Fatal("blank screen")
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Fatalf("missing %q in:\n%s", w, out)
				}
			}
		})
	}
}

// An errored poll that still returned sessions keeps the list: the error goes to
// the status bar, it does not replace the screen with an explanation.
func TestErrorWithSessionsKeepsTheList(t *testing.T) {
	m := renderModel(120, 20)
	m.scanErr = errors.New("harness: /proc unreadable")
	out := ansi.Strip(m.render())
	if strings.Contains(out, "discovery failed") {
		t.Fatalf("a partial fleet is not a failed discovery:\n%s", out)
	}
	if !strings.Contains(out, "quiet-worker") {
		t.Fatalf("the rows we did get must still be listed:\n%s", out)
	}
	if !strings.Contains(out, "/proc unreadable") {
		t.Fatalf("the error belongs in the status bar:\n%s", out)
	}
}

func TestCrampedTerminalSaysWhatItNeeds(t *testing.T) {
	for _, sz := range [][2]int{{1, 1}, {10, 4}, {20, 8}, {33, 20}, {80, 5}} {
		m := renderModel(sz[0], sz[1])
		out := m.render()
		if strings.TrimSpace(ansi.Strip(out)) == "" {
			t.Fatalf("%v: blank screen", sz)
		}
		if got := len(strings.Split(out, "\n")); got != sz[1] {
			t.Fatalf("%v: %d lines, want %d", sz, got, sz[1])
		}
	}
	// With room for the sentence, it is a sentence.
	m := renderModel(30, 10)
	out := ansi.Strip(m.render())
	for _, want := range []string{"hv", "1 waiting", "want 34x6", "widen the window"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in cramped view:\n%s", want, out)
		}
	}
}

// TestHelpCoversEveryBinding is the anti-drift test. Help text and the key
// handler read the same slice, and this asserts the slice stays whole in both
// directions: every documented key really maps to the action it claims, and every
// action a list-mode key can produce is documented.
func TestHelpCoversEveryBinding(t *testing.T) {
	rows := helpRows()
	if len(rows) < 10 {
		t.Fatalf("help looks truncated: %d rows", len(rows))
	}

	// Direction 1: each documented binding's keys really resolve to its action.
	for _, b := range bindings {
		if b.desc == "" {
			continue
		}
		for _, k := range b.keys {
			got := mapKey(k, k, modeList)
			if b.mark {
				if got.Action != actMark || got.Mark != int(k[0]-'0') {
					t.Fatalf("documented mark key %q maps to %+v", k, got)
				}
				continue
			}
			if got.Action != b.act {
				t.Fatalf("documented key %q maps to %q, help says %q", k, got.Action, b.act)
			}
		}
	}

	// Direction 2: every action reachable from modeList is described somewhere.
	documented := map[action]bool{}
	for _, b := range bindings {
		if b.desc != "" {
			documented[b.act] = true
		}
	}
	for _, b := range bindings {
		if !b.modes.has(modeList) {
			continue
		}
		if !documented[b.act] {
			t.Fatalf("action %q is bound in list mode but absent from help", b.act)
		}
	}

	// And the rendered overlay actually contains them.
	m := renderModel(120, 30)
	m.mode = modeHelp
	out := ansi.Strip(m.render())
	for _, r := range rows {
		if !strings.Contains(out, r.Desc) {
			t.Fatalf("help overlay is missing %q:\n%s", r.Desc, out)
		}
	}
}

func TestHelpLinesAreAlignedAndPlain(t *testing.T) {
	ls := helpLines()
	if len(ls) == 0 {
		t.Fatal("no help lines")
	}
	for _, l := range ls {
		if l != ansi.Strip(l) {
			t.Fatalf("help lines must be plain text (styled later): %q", l)
		}
	}
	// The description column starts at the same cell on every line.
	rows := helpRows()
	if len(rows) != len(ls) {
		t.Fatalf("%d rows, %d lines", len(rows), len(ls))
	}
	col := -1
	for i, l := range ls {
		at := strings.Index(l, rows[i].Desc)
		if at < 0 {
			t.Fatalf("line %q lost its description %q", l, rows[i].Desc)
		}
		start := displayWidth(l[:at])
		if col == -1 {
			col = start
		} else if start != col {
			t.Fatalf("description column moved: %q starts at %d, want %d", l, start, col)
		}
	}
}

func TestHintLineOnlyNamesRealKeys(t *testing.T) {
	hint := hintLine()
	for _, part := range strings.Split(hint, " · ") {
		key := strings.Fields(part)[0]
		if key == "j/k" {
			continue
		}
		if got := mapKey(key, key, modeList); got.Action == actNone {
			t.Fatalf("footer hint names %q, which does nothing", key)
		}
	}
}

func TestRowColumnsStayInsideTheWidth(t *testing.T) {
	for w := minWidth; w <= 220; w++ {
		nameW, metaW, whyW := rowColumns(w)
		if nameW < 1 {
			t.Fatalf("w=%d: no name column", w)
		}
		used := gutterWidth + nameW
		if metaW > 0 {
			used += 1 + metaW
		}
		if whyW > 0 {
			used += 1 + whyW
		}
		if used > w {
			t.Fatalf("w=%d: columns use %d cells (%d/%d/%d)", w, used, nameW, metaW, whyW)
		}
		// Past a comfortable width every column must be present: dropping the
		// reason on a 100-column terminal would be the Inbox refusing to explain
		// itself.
		if w >= 80 && (metaW == 0 || whyW == 0) {
			t.Fatalf("w=%d dropped a column: %d/%d/%d", w, nameW, metaW, whyW)
		}
	}
}

func TestWrapLimitKeepsTextAndMarksTheCut(t *testing.T) {
	got := wrapLimit(promptName, 20, 2)
	if len(got) != 2 {
		t.Fatalf("want 2 lines, got %d: %q", len(got), got)
	}
	for _, l := range got {
		if displayWidth(l) > 20 {
			t.Fatalf("line over width: %q", l)
		}
	}
	if !strings.HasSuffix(got[1], "…") {
		t.Fatalf("a cut wrap must say so: %q", got[1])
	}
	// Short text is untouched and unmarked.
	if got := wrapLimit("crm", 20, 3); len(got) != 1 || got[0] != "crm" {
		t.Fatalf("short text should pass through: %q", got)
	}
}

// Degraded render paths must not emit half an escape sequence either (the whole
// frame is SGR-only by construction: cut plain text, then style it).
func TestDegradedRendersEmitOnlyWholeSGRSequences(t *testing.T) {
	check := func(t *testing.T, out string) {
		t.Helper()
		for i := 0; i < len(out); i++ {
			if out[i] != 0x1b {
				continue
			}
			rest := out[i+1:]
			if !strings.HasPrefix(rest, "[") {
				t.Fatalf("escape not followed by CSI at %d: %q", i, out)
			}
			end := strings.IndexFunc(rest[1:], func(r rune) bool {
				return r != ';' && (r < '0' || r > '9')
			})
			if end < 0 || rest[1+end] != 'm' {
				t.Fatalf("unterminated escape at %d: %q", i, out)
			}
		}
	}
	cases := map[string]func(*model){
		"cramped":  func(m *model) { m.width, m.height = 12, 4 },
		"empty":    func(m *model) { m.items, m.counts = nil, nil },
		"errored":  func(m *model) { m.items, m.scanErr = nil, errors.New(promptName) },
		"filtered": func(m *model) { m.filter = "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz" },
		"help":     func(m *model) { m.mode = modeHelp },
		"wide":     func(m *model) { m.items[0].Session.Name = "日本語のとても長いセッション名前です" },
	}
	for name, setup := range cases {
		for _, sz := range [][2]int{{1, 1}, {20, 8}, {40, 10}, {90, 24}, {200, 50}} {
			t.Run(fmt.Sprintf("%s/%dx%d", name, sz[0], sz[1]), func(t *testing.T) {
				m := renderModel(sz[0], sz[1])
				setup(m)
				check(t, m.render())
			})
		}
	}
}

// --- regressions found reviewing the polish pass ---

// TestSplitLayoutUsesTheWholeWidthAndPinsTheDivider is the bug the width work
// missed. lipgloss pads a horizontally joined block to the width of its OWN
// widest line, not to the width it was budgeted, so a list of short rows left
// the frame 7 cells narrower than the terminal and put the divider wherever the
// longest reason string happened to end — and moved it again on the next poll,
// when that string changed length. That is exactly the "selection must not move
// under the hand" rule applied to the layout.
func TestSplitLayoutUsesTheWholeWidthAndPinsTheDivider(t *testing.T) {
	dividerCols := func(out string) []int {
		var cols []int
		for _, l := range strings.Split(out, "\n") {
			plain := ansi.Strip(l)
			if at := strings.Index(plain, "│"); at >= 0 {
				cols = append(cols, displayWidth(plain[:at]))
			}
		}
		return cols
	}

	for _, w := range []int{90, 100, 120, 200} {
		for _, grouped := range []bool{true, false} {
			m := renderModel(w, 20)
			m.grouped = grouped
			out := m.render()
			for i, l := range strings.Split(out, "\n") {
				if got := displayWidth(l); got != w {
					t.Fatalf("w=%d grouped=%v: line %d is %d cells, want exactly %d: %q",
						w, grouped, i, got, w, ansi.Strip(l))
				}
			}
			cols := dividerCols(out)
			if len(cols) < 2 {
				t.Fatalf("w=%d: expected a divider on every body line, found %d", w, len(cols))
			}
			for _, c := range cols[1:] {
				if c != cols[0] {
					t.Fatalf("w=%d grouped=%v: divider is ragged: %v", w, grouped, cols)
				}
			}

			// And it does not move when only the row CONTENT changes, which is
			// what a poll does.
			short := renderModel(w, 20)
			short.grouped = grouped
			short.items[0].Why = "?"
			short.items[1].Why = "x"
			short.items[0].Session.Name = "a"
			short.items[1].Session.Name = "b"
			if got := dividerCols(short.render()); len(got) == 0 || got[0] != cols[0] {
				t.Fatalf("w=%d grouped=%v: divider moved with content: %v vs %v",
					w, grouped, got, cols)
			}
		}
	}
}

// Below the preview floor there is no second column, and the list owns the width.
func TestNarrowLayoutHasNoDivider(t *testing.T) {
	m := renderModel(previewWidthFloor-1, 12)
	out := ansi.Strip(m.render())
	if strings.Contains(out, "│") {
		t.Fatalf("the preview must be dropped, not squeezed:\n%s", out)
	}
}

// fakeAnnotator records the call and stamps a target on every session.
type fakeAnnotator struct {
	calls int
	err   error
	hadDL bool
}

func (f *fakeAnnotator) Annotate(ctx context.Context, sessions []fleet.Session) ([]fleet.Session, error) {
	f.calls++
	_, f.hadDL = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	for i := range sessions {
		sessions[i].TmuxTarget = "main:0.1"
	}
	return sessions, nil
}

// TestScanOnceAnnotatesTmuxTargets: the console wires `enter` to Runner.Jump for
// any session with a TmuxTarget, and model.activate() falls through to "not in
// tmux: nothing to attach to" without one. Nothing in the chain but the
// annotator can set that field — a Source reports the session it found, not the
// pane containing it — so before this the jump path was dead code in the TUI
// while `hv -once`, which annotates, reported the target.
func TestScanOnceAnnotatesTmuxTargets(t *testing.T) {
	now := time.Unix(1700000000, 0)
	src := fakeSource{name: "claude", sessions: []fleet.Session{
		{ID: "i", PID: 4242, Kind: fleet.KindInteractive, State: fleet.StateWorking, StartedAt: now},
	}}

	ann := &fakeAnnotator{}
	res := scanOnce(context.Background(), []fleet.Source{src}, now, ann)
	if ann.calls != 1 {
		t.Fatalf("annotator called %d times, want 1", ann.calls)
	}
	if !ann.hadDL {
		t.Fatal("the annotator shells out to tmux and walks /proc: it must get a deadline")
	}
	if len(res.Items) != 1 || res.Items[0].Session.TmuxTarget != "main:0.1" {
		t.Fatalf("tmux target did not reach the ranked item: %+v", res.Items)
	}

	// An interactive session WITH a target is jumpable; the status line proves
	// the annotation is what unlocks the jump rather than a cosmetic field.
	m := newModel(Options{Runner: &recRunner{}})
	m.annotator = nil
	m.items, m.focusID = res.Items, "i"
	if cmd := m.activate(); cmd == nil {
		t.Fatalf("enter should jump, status was %q", m.status)
	}
	if !strings.Contains(m.status, "main:0.1") {
		t.Fatalf("status should name the pane, got %q", m.status)
	}
}

// tmux is optional. No server, or no tmux at all, is not a scan failure and must
// not push "executable file not found" into the status bar every two seconds.
func TestTmuxFailureIsNotAScanError(t *testing.T) {
	now := time.Unix(1700000000, 0)
	src := fakeSource{name: "claude", sessions: []fleet.Session{
		{ID: "a", State: fleet.StateWorking, StartedAt: now},
	}}
	ann := &fakeAnnotator{err: errors.New("exec: \"tmux\": executable file not found in $PATH")}
	res := scanOnce(context.Background(), []fleet.Source{src}, now, ann)
	if res.Err != nil {
		t.Fatalf("optional tmux must not become a scan error: %v", res.Err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("a failed annotation must not cost the fleet: %+v", res.Items)
	}
	if res.Items[0].Session.TmuxTarget != "" {
		t.Fatal("a failed annotation must not be applied")
	}

	// A nil annotator is the test/no-op path and touches no process.
	if got := scanOnce(context.Background(), []fleet.Source{src}, now, nil); len(got.Items) != 1 || got.Err != nil {
		t.Fatalf("nil annotator broke the scan: %+v", got)
	}
}

// TestDocsKeyTableMatchesTheKeymap closes the one drift hole the keymap table
// left open: docs/HV.md hand-mirrors `bindings`, and a doc that names a key the
// binary does not have is the same lie as a stale `?` screen.
func TestDocsKeyTableMatchesTheKeymap(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "HV.md"))
	if err != nil {
		t.Skipf("docs/HV.md not readable from here: %v", err)
	}
	// Collect the descriptions in the doc's key table: rows of | `k` | desc |.
	doc := map[string]bool{}
	for _, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "| `") {
			continue
		}
		cells := strings.Split(strings.Trim(l, "|"), "|")
		if len(cells) != 2 {
			continue
		}
		doc[strings.TrimSpace(cells[1])] = true
	}
	if len(doc) < 10 {
		t.Fatalf("could not parse the key table out of docs/HV.md (%d rows)", len(doc))
	}
	for _, r := range helpRows() {
		if !doc[r.Desc] {
			t.Errorf("docs/HV.md key table does not carry %q (keys %q) as the keymap words it", r.Desc, r.Keys)
		}
	}
}

// The status bar is the one line that must never wrap: a footer one cell too wide
// wraps, the frame grows a line, and the list loses its last row. This drives
// renderFooter directly because render() routes narrow terminals to the cramped
// screen, so the full-fleet-at-minimum-width case is otherwise never exercised.
func TestFooterNeverExceedsTheWidth(t *testing.T) {
	full := map[rank.Bucket]int{
		rank.BucketBlocked: 12, rank.BucketDone: 34,
		rank.BucketWorking: 56, rank.BucketUnknown: 78,
	}
	for w := 1; w <= 120; w++ {
		for _, tc := range []struct {
			name  string
			setup func(*model)
		}{
			{"full counts", func(m *model) { m.counts = full }},
			{"no blocked", func(m *model) {
				m.counts = map[rank.Bucket]int{rank.BucketWorking: 9}
			}},
			{"empty fleet", func(m *model) { m.counts = map[rank.Bucket]int{} }},
			{"long error", func(m *model) {
				m.counts = full
				m.scanErr = errors.New(promptName)
			}},
			{"filter box", func(m *model) {
				m.counts = full
				m.mode, m.filter = modeFilter, strings.Repeat("z", 40)
			}},
		} {
			m := newModel(Options{})
			m.annotator = nil
			m.width, m.height = w, 24
			tc.setup(m)
			got := m.renderFooter(w)
			if strings.Contains(got, "\n") {
				t.Fatalf("w=%d %s: footer is more than one line: %q", w, tc.name, got)
			}
			if n := displayWidth(got); n > w {
				t.Fatalf("w=%d %s: footer is %d cells: %q", w, tc.name, n, ansi.Strip(got))
			}
		}
	}
}
