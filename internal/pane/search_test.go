package pane

import (
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

// textRow builds a row of single-width cells, with CJK and other wide runes
// given width 2 and a zero-width continuation cell after them, as x/vt stores
// them.
func textRow(s string) Row {
	var cells []Cell
	for _, r := range s {
		if r >= 0x1100 && (r <= 0x115f || (r >= 0x2e80 && r <= 0xa4cf) || (r >= 0xac00 && r <= 0xd7a3) || (r >= 0xf900 && r <= 0xfaff) || (r >= 0xff00 && r <= 0xff60) || r >= 0x1f300) {
			cells = append(cells, Cell{Content: string(r), Width: 2}, Cell{})
			continue
		}
		cells = append(cells, Cell{Content: string(r), Width: 1})
	}
	return RowFromCells(cells)
}

func search(t *testing.T, rows []Row, cols int, q Query) []Match {
	t.Helper()
	m, err := NewMatcher(q)
	if err != nil {
		t.Fatalf("NewMatcher(%+v): %v", q, err)
	}
	return m.Search(rows, cols, 0, nil)
}

func TestSearchLiteralAndSmartCase(t *testing.T) {
	rows := []Row{textRow("Error: disk full"), textRow("no error here"), textRow("ERROR again")}
	got := search(t, rows, 40, Query{Pattern: "error"})
	want := []Match{
		{Line: 0, Col: 0, EndLine: 0, EndCol: 5},
		{Line: 1, Col: 3, EndLine: 1, EndCol: 8},
		{Line: 2, Col: 0, EndLine: 2, EndCol: 5},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lower-case pattern must match every case:\n got %+v\nwant %+v", got, want)
	}
	// An upper-case letter makes the search exact.
	got = search(t, rows, 40, Query{Pattern: "Error"})
	if len(got) != 1 || got[0].Line != 0 {
		t.Fatalf("mixed-case pattern must match exactly: %+v", got)
	}
	got = search(t, rows, 40, Query{Pattern: "ERROR"})
	if len(got) != 1 || got[0].Line != 2 {
		t.Fatalf("upper-case pattern must match exactly: %+v", got)
	}
}

func TestSearchLiteralIsLiteral(t *testing.T) {
	rows := []Row{textRow("a.b axb (x)")}
	got := search(t, rows, 40, Query{Pattern: "a.b"})
	if len(got) != 1 || got[0].Col != 0 {
		t.Fatalf("literal search treated . as a wildcard: %+v", got)
	}
	got = search(t, rows, 40, Query{Pattern: "(x)"})
	if len(got) != 1 || got[0].Col != 8 {
		t.Fatalf("literal parentheses: %+v", got)
	}
}

func TestSearchRegex(t *testing.T) {
	rows := []Row{textRow("exit code 137"), textRow("Exit code 0")}
	got := search(t, rows, 40, Query{Pattern: `exit code \d+`, Regex: true})
	want := []Match{{0, 0, 0, 13}, {1, 0, 1, 11}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("regex with smart case:\n got %+v\nwant %+v", got, want)
	}
	if _, err := NewMatcher(Query{Pattern: "(", Regex: true}); err == nil {
		t.Fatal("a broken regex compiled")
	}
	// A pattern that can match nothing must not report empty matches.
	if got := search(t, rows, 40, Query{Pattern: `z*`, Regex: true}); len(got) != 0 {
		t.Fatalf("zero-length regex matches reported: %+v", got)
	}
}

func TestSearchEmptyPattern(t *testing.T) {
	if _, err := NewMatcher(Query{}); err != ErrEmptyPattern {
		t.Fatalf("empty pattern: %v", err)
	}
}

// A wide character is two columns; a match after one starts two columns on,
// and a match on one covers both halves.
func TestSearchWideCells(t *testing.T) {
	rows := []Row{textRow("日本語 error 日本")}
	got := search(t, rows, 40, Query{Pattern: "error"})
	if want := []Match{{0, 7, 0, 12}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("match after wide cells:\n got %+v\nwant %+v", got, want)
	}
	got = search(t, rows, 40, Query{Pattern: "本語"})
	if want := []Match{{0, 2, 0, 6}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("match on wide cells:\n got %+v\nwant %+v", got, want)
	}
	// The continuation cell must not read as a space between the halves.
	if got := search(t, rows, 40, Query{Pattern: "日 本"}); len(got) != 0 {
		t.Fatalf("continuation cell read as a blank: %+v", got)
	}
	got = search(t, rows, 40, Query{Pattern: "🙂"})
	if len(got) != 0 {
		t.Fatalf("phantom match: %+v", got)
	}
	rows = []Row{textRow("ok 🙂 done")}
	if got := search(t, rows, 40, Query{Pattern: "🙂 d"}); !reflect.DeepEqual(got, []Match{{0, 3, 0, 7}}) {
		t.Fatalf("emoji match: %+v", got)
	}
}

// A soft-wrapped row continues onto the next, so a word the terminal broke is
// still one word; a hard line end is not crossed.
func TestSearchAcrossWrappedRows(t *testing.T) {
	a := textRow("the build fai")
	a.Wrapped = true
	rows := []Row{a, textRow("led twice"), textRow("fai"), textRow("led")}
	got := search(t, rows, 13, Query{Pattern: "failed"})
	want := []Match{{Line: 0, Col: 10, EndLine: 1, EndCol: 3}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("wrapped match:\n got %+v\nwant %+v", got, want)
	}
	// A wide character that did not fit leaves the last column blank and wraps.
	b := textRow("abc")
	b.Wrapped = true
	got = search(t, []Row{b, textRow("日x")}, 4, Query{Pattern: "c日x"})
	if want := []Match{{0, 2, 1, 3}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("wrap at a wide char:\n got %+v\nwant %+v", got, want)
	}
}

func TestSearchTrailingBlanksAreNotText(t *testing.T) {
	cells := []Cell{{Content: "x", Width: 1}, {Content: " ", Width: 1}, {Content: " ", Width: 1}}
	rows := []Row{RowFromCells(cells)}
	if got := search(t, rows, 10, Query{Pattern: "x "}); len(got) != 0 {
		t.Fatalf("trailing padding matched: %+v", got)
	}
}

func TestSearchMax(t *testing.T) {
	rows := []Row{textRow("aaaa"), textRow("aaaa")}
	got := search(t, rows, 10, Query{Pattern: "a", Max: 3})
	if len(got) != 3 {
		t.Fatalf("Max 3 gave %d matches", len(got))
	}
}

func TestSearchFirstLineOffsetsNumbering(t *testing.T) {
	m, _ := NewMatcher(Query{Pattern: "x"})
	got := m.Search([]Row{textRow("x")}, 10, 41, nil)
	if len(got) != 1 || got[0].Line != 41 || got[0].EndLine != 41 {
		t.Fatalf("numbering: %+v", got)
	}
}

func TestSearchSnapshotSkipsTheAltScreen(t *testing.T) {
	s := &Snapshot{Cols: 20, Rows: 1, Scrollback: []Row{textRow("needle old")}, Grid: []Row{textRow("needle now")}}
	got, err := SearchSnapshot(s, Query{Pattern: "needle"})
	if err != nil || len(got) != 2 || got[0].Line != 0 || got[1].Line != 1 {
		t.Fatalf("main screen: %+v %v", got, err)
	}
	s.AltScreen, s.Scrollback = true, nil
	got, err = SearchSnapshot(s, Query{Pattern: "needle"})
	if err != nil || len(got) != 0 {
		t.Fatalf("alt-screen frame searched: %+v %v", got, err)
	}
}

// The real backend: history that scrolled off is found, numbered before the
// grid, and an alt-screen frame is never searched.
func TestVTSearch(t *testing.T) {
	v := NewVT(20, 3, 100)
	go func() { _, _ = io.Copy(io.Discard, v.Input()) }()
	defer v.Close()
	var b strings.Builder
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&b, "line %d\r\n", i)
	}
	b.WriteString("NEEDLE here")
	if _, err := v.Write([]byte(b.String())); err != nil {
		t.Fatal(err)
	}
	var _ PaneBackend = v // the seam did not grow: VT is still a PaneBackend
	var s Searcher = v
	got, err := s.Search(Query{Pattern: "line 3"})
	if err != nil || len(got) != 1 {
		t.Fatalf("history search: %+v %v", got, err)
	}
	if got[0].Line != 3 || got[0].Col != 0 || got[0].EndCol != 6 {
		t.Fatalf("history match position: %+v", got[0])
	}
	got, _ = s.Search(Query{Pattern: "needle"})
	if len(got) != 1 {
		t.Fatalf("grid search: %+v", got)
	}
	ring := v.em.ScrollbackLen()
	if got[0].Line < ring {
		t.Fatalf("grid match numbered inside the ring: line %d, ring %d", got[0].Line, ring)
	}

	// Enter the alt screen and draw a frame there: it must not be searched.
	if _, err := v.Write([]byte("\x1b[?1049h\x1b[HALTFRAME")); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Search(Query{Pattern: "altframe"}); len(got) != 0 {
		t.Fatalf("alt-screen frame searched: %+v", got)
	}
	if got, _ := s.Search(Query{Pattern: "line 3"}); len(got) != 1 {
		t.Fatalf("history lost while on the alt screen: %+v", got)
	}
}

// The search allocates for matches, not per row: a large scrollback with few
// hits must cost a handful of allocations once the Matcher's buffers are warm.
func TestSearchAllocations(t *testing.T) {
	rows := make([]Row, 2000)
	for i := range rows {
		rows[i] = textRow(fmt.Sprintf("%04d some agent output with no hits in it at all", i))
	}
	m, _ := NewMatcher(Query{Pattern: "needle"})
	m.Search(rows, 80, 0, nil)
	allocs := testing.AllocsPerRun(5, func() { m.Search(rows, 80, 0, nil) })
	if allocs > 0 {
		t.Fatalf("a search with no hits allocated %v times", allocs)
	}
}
