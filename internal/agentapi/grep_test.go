package agentapi

import (
	"reflect"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

func plainRows(lines ...string) []pane.Row {
	out := make([]pane.Row, len(lines))
	for i, l := range lines {
		cells := make([]pane.Cell, 0, len(l))
		for _, r := range l {
			cells = append(cells, pane.Cell{Content: string(r), Width: 1})
		}
		out[i] = pane.RowFromCells(cells)
	}
	return out
}

// Lines are numbered from the top of the screen, history negative, so a number
// names the same line whatever window was read.
func TestGrepNumbersFromTheTopOfTheScreen(t *testing.T) {
	s := &pane.Snapshot{Cols: 40, Rows: 2,
		Scrollback: plainRows("old error", "fine", "another ERROR"),
		Grid:       plainRows("error now", "prompt>")}
	q, err := GrepQuery("error", false)
	if err != nil {
		t.Fatal(err)
	}
	g := grepSnapshot(s, s.Grid, q, GrepHistory)
	var lines []int
	for _, m := range g.Matches {
		lines = append(lines, m.Line)
	}
	if !reflect.DeepEqual(lines, []int{-3, -1, 0}) || g.Searched != 5 {
		t.Fatalf("lines %v searched %d; want [-3 -1 0] of 5", lines, g.Searched)
	}
	if g.Matches[1].Text != "another ERROR" || g.Matches[1].Col != 8 || g.Matches[1].EndCol != 13 {
		t.Fatalf("match: %+v", g.Matches[1])
	}
	// A smaller history window keeps the numbers.
	g = grepSnapshot(s, s.Grid, q, 1)
	if len(g.Matches) != 2 || g.Matches[0].Line != -1 || g.Searched != 3 {
		t.Fatalf("window of 1: %+v", g)
	}
}

// An agent that draws on the alternate screen (Claude Code) is searched as it
// looks now: peek prints that frame, so -grep must find what peek shows (#111).
func TestGrepSearchesTheAltScreenFrame(t *testing.T) {
	s := &pane.Snapshot{Cols: 40, Rows: 2, AltScreen: true,
		Scrollback: plainRows("error in history"),
		Grid:       plainRows("PAPAYA on alt", "prompt>")}
	q, _ := GrepQuery("papaya", false)
	g := grepSnapshot(s, s.Grid, q, GrepHistory)
	if len(g.Matches) != 1 || g.Matches[0].Line != 0 || g.Matches[0].Text != "PAPAYA on alt" || g.Searched != 3 {
		t.Fatalf("alt screen: %+v (want the one match on line 0 of 3 searched)", g)
	}
	q, _ = GrepQuery("nothing", false)
	if g := grepSnapshot(s, s.Grid, q, GrepHistory); len(g.Matches) != 0 || g.Matches == nil {
		t.Fatalf("no match: %+v (want an empty, non-nil list)", g)
	}
}

func TestGrepQueryChecksThePattern(t *testing.T) {
	if _, err := GrepQuery("", false); err == nil {
		t.Fatal("empty pattern accepted")
	}
	if _, err := GrepQuery("(", true); err == nil {
		t.Fatal("broken regex accepted")
	}
	if _, err := GrepQuery("(", false); err != nil {
		t.Fatalf("a literal ( refused: %v", err)
	}
}

func TestGrepCapsMatches(t *testing.T) {
	rows := make([]string, GrepMax+5)
	for i := range rows {
		rows[i] = "x"
	}
	s := &pane.Snapshot{Cols: 10, Rows: len(rows), Grid: plainRows(rows...)}
	q, _ := GrepQuery("x", false)
	g := grepSnapshot(s, s.Grid, q, GrepHistory)
	if len(g.Matches) != GrepMax || !g.Capped {
		t.Fatalf("%d matches, capped %v", len(g.Matches), g.Capped)
	}
}
