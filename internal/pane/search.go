package pane

import (
	"bytes"
	"errors"
	"regexp"
	"unicode"
	"unicode/utf8"
)

// Scrollback search (#48).
//
// Search is an OPTIONAL capability, as roadmap.go note 2 requires: [Searcher] is
// a separate interface a backend may also implement, and [PaneBackend] does not
// grow. The matching itself is [Matcher], which works on [Row]s, so the same
// code searches a live backend's ring and a [Snapshot] that came over the wire
// — copy mode searches the frozen snapshot it is showing, and `hv peek -grep`
// searches the snapshot the daemon served.

// Searcher is implemented by a backend that can search its own history.
//
// Search finds q in the scrollback ring and the visible grid, oldest line
// first. Lines are numbered as one sequence: ring lines from 0 (the oldest line
// still held), then the grid's rows. While the alternate screen is up only the
// ring is searched: alt-screen frames are a program's redraws, never history,
// and they never enter the ring either.
type Searcher interface {
	Search(q Query) ([]Match, error)
}

// Query is what to look for.
//
// Case is smart: a pattern with no upper-case letter matches either case, and
// one with any upper-case letter matches exactly. Literal is the default;
// Regex makes Pattern a Go regular expression (RE2 syntax).
type Query struct {
	Pattern string
	Regex   bool
	// Max stops the search after this many matches; 0 means no limit. A single
	// letter over a full ring is millions of hits, and no reader wants them all.
	Max int
}

// Match is one hit, in cell coordinates.
//
// (Line, Col) is the first cell of the match; (EndLine, EndCol) is one past its
// last cell, so EndCol is exclusive. EndLine differs from Line only when the
// match runs across a soft wrap ([Row].Wrapped). Columns count cells, not
// bytes or runes: a wide (CJK, emoji) character occupies two columns and a
// match that starts on it starts at its left half.
type Match struct {
	Line    int `json:"line"`
	Col     int `json:"col"`
	EndLine int `json:"endLine"`
	EndCol  int `json:"endCol"`
}

// ErrEmptyPattern is returned for a query with nothing to look for.
var ErrEmptyPattern = errors.New("empty search pattern")

// FoldCase reports whether q matches case-insensitively: true when the pattern
// has no upper-case letter (smart case).
func (q Query) FoldCase() bool {
	for _, r := range q.Pattern {
		if unicode.IsUpper(r) {
			return false
		}
	}
	return true
}

// Matcher is a compiled [Query]. It keeps its scratch buffers between calls, so
// searching many rows (or searching again) allocates only for the matches it
// returns. A Matcher is not safe for concurrent use.
type Matcher struct {
	q    Query
	fold bool
	lit  []byte
	re   *regexp.Regexp

	// One logical line at a time: its text, and for each cell that produced
	// text, where that text starts and which cell it is.
	text  []byte
	start []int
	cell  []cellPos
}

type cellPos struct {
	line, col, width int
}

// NewMatcher compiles q. It fails for an empty pattern and for a regular
// expression that does not parse.
func NewMatcher(q Query) (*Matcher, error) {
	if q.Pattern == "" {
		return nil, ErrEmptyPattern
	}
	m := &Matcher{q: q, fold: q.FoldCase()}
	if q.Regex {
		expr := q.Pattern
		if m.fold {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, err
		}
		m.re = re
		// The regexp does its own case folding; the text stays as written.
		m.fold = false
	} else {
		m.lit = appendFolded(nil, q.Pattern, m.fold)
	}
	return m, nil
}

// Search appends the matches in rows to out and returns it. rows are numbered
// from firstLine. cols is the width a wrapped row is read at; a row wider than
// cols (history from before a resize) is read at its own width.
//
// A logical line is a run of rows joined by [Row].Wrapped, so a word the
// terminal broke across two rows is still found. Rows are never otherwise
// joined: a match never spans a hard line end.
func (m *Matcher) Search(rows []Row, cols, firstLine int, out []Match) []Match {
	m.text, m.start, m.cell = m.text[:0], m.start[:0], m.cell[:0]
	for i := range rows {
		m.appendRow(&rows[i], firstLine+i)
		if rows[i].Wrapped && i+1 < len(rows) {
			continue
		}
		out = m.scan(out)
		if m.q.Max > 0 && len(out) >= m.q.Max {
			return out[:m.q.Max]
		}
		m.text, m.start, m.cell = m.text[:0], m.start[:0], m.cell[:0]
	}
	return out
}

// appendRow adds one row's cells to the current logical line. A zero-width
// cell under a wide neighbour is its right half and produces no text; an
// empty cell anywhere else is a blank.
func (m *Matcher) appendRow(r *Row, line int) {
	col, cover := 0, 0
	for _, run := range r.Runs {
		c := &run.Cell
		for n := 0; n < run.N; n++ {
			if cover > 0 {
				cover--
				if c.Width == 0 && c.Content == "" {
					col++
					continue
				}
			}
			w := c.Width
			if w < 1 {
				w = 1
			}
			m.start = append(m.start, len(m.text))
			m.cell = append(m.cell, cellPos{line: line, col: col, width: w})
			if c.Content == "" {
				m.text = append(m.text, ' ')
			} else {
				m.text = appendFolded(m.text, c.Content, m.fold)
			}
			cover = w - 1
			col++
		}
	}
}

// scan finds the pattern in the current logical line. Trailing blanks are
// padding, not text, and are left out so "foo " does not match a line's end.
func (m *Matcher) scan(out []Match) []Match {
	n := len(m.cell)
	for n > 0 && string(m.text[m.start[n-1]:]) == " " {
		m.text = m.text[:m.start[n-1]]
		n--
	}
	m.start, m.cell = m.start[:n], m.cell[:n]
	if n == 0 {
		return out
	}
	if m.re != nil {
		for _, loc := range m.re.FindAllIndex(m.text, -1) {
			if loc[1] > loc[0] {
				out = append(out, m.match(loc[0], loc[1]))
			}
			if m.q.Max > 0 && len(out) >= m.q.Max {
				return out
			}
		}
		return out
	}
	for off := 0; off < len(m.text); {
		i := bytes.Index(m.text[off:], m.lit)
		if i < 0 {
			break
		}
		s := off + i
		e := s + len(m.lit)
		out = append(out, m.match(s, e))
		if m.q.Max > 0 && len(out) >= m.q.Max {
			return out
		}
		off = e
	}
	return out
}

// match turns a byte range of the logical line into cell coordinates.
func (m *Matcher) match(s, e int) Match {
	a := m.cell[m.cellAt(s)]
	b := m.cell[m.cellAt(e-1)]
	return Match{Line: a.line, Col: a.col, EndLine: b.line, EndCol: b.col + b.width}
}

// cellAt is the index of the cell whose text contains byte off.
func (m *Matcher) cellAt(off int) int {
	lo, hi := 0, len(m.start)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if m.start[mid] <= off {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// appendFolded appends s, lower-cased when fold is set. ASCII is done a byte at
// a time; anything else rune by rune.
func appendFolded(dst []byte, s string, fold bool) []byte {
	if !fold {
		return append(dst, s...)
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			dst = append(dst, c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		dst = utf8.AppendRune(dst, unicode.ToLower(r))
		i += size
	}
	return dst
}

// SearchSnapshot searches a snapshot the way [Searcher] searches a live pane:
// its scrollback window, then its grid, numbered as one sequence from 0. A
// snapshot taken on the alternate screen has no scrollback and its grid is not
// searched, so it has no matches.
func SearchSnapshot(s *Snapshot, q Query) ([]Match, error) {
	m, err := NewMatcher(q)
	if err != nil || s == nil {
		return nil, err
	}
	out := m.Search(s.Scrollback, s.Cols, 0, nil)
	if !s.AltScreen && (q.Max == 0 || len(out) < q.Max) {
		out = m.Search(s.Grid, s.Cols, len(s.Scrollback), out)
	}
	return out, nil
}

var _ Searcher = (*VT)(nil)

// Search implements [Searcher] over the whole ring, not a snapshot window. It
// holds mu while it copies the rows out and searches after releasing it, so a
// long search never stalls the pane's writer.
func (v *VT) Search(q Query) ([]Match, error) {
	m, err := NewMatcher(q)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return nil, ErrClosed
	}
	cols, rows := v.em.Width(), v.em.Height()
	var ring []Row
	if total := v.em.ScrollbackLen(); total > 0 {
		sb := v.em.Scrollback()
		ring = make([]Row, 0, total)
		for i := 0; i < total; i++ {
			ring = append(ring, rowFromUVLine(sb.Line(i)))
		}
	}
	var grid []Row
	if !v.em.IsAltScreen() {
		grid = make([]Row, 0, rows)
		line := make([]Cell, cols)
		for y := 0; y < rows; y++ {
			for x := 0; x < cols; x++ {
				if c := v.em.CellAt(x, y); c != nil {
					line[x] = fromUVCell(c)
				} else {
					line[x] = Cell{}
				}
			}
			grid = append(grid, RowFromCells(line))
		}
	}
	v.mu.Unlock()

	out := m.Search(ring, cols, 0, nil)
	if q.Max == 0 || len(out) < q.Max {
		out = m.Search(grid, cols, len(ring), out)
	}
	return out, nil
}
