package ui

import (
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// screen is the Console's own cell buffer: the thing that makes the pane view
// damage-driven instead of redrawn.
//
// Why a buffer at all, when bubbletea wants a whole frame string from View()?
// Because the expensive half of painting eight panes is not joining strings, it
// is asking every backend for every cell: [pane.PaneBackend.Cell] takes the
// emulator's lock once per cell and clones the cell out of live storage. A quiet
// pane must cost zero of those calls, and the only way to skip them is to keep
// last frame's cells somewhere. That somewhere is this.
//
// So the paint path is: drain each backend's [pane.PaneBackend.Damage], write
// only the cells those regions cover into this buffer, and serialise the buffer.
// Serialising is pure string work over memory we already own — no locks, no
// backends. [screen.writes] counts cell writes so a test can assert that a quiet
// pane produced none (TestQuietPaneCostsNoCellWrites).
//
// The buffer is NOT a lipgloss layout. Pane rectangles come from
// internal/hv/layout and are absolute; a vertical join would re-derive them and
// get a different answer the first time a divider landed on an odd column.
type screen struct {
	w, h  int
	cells []scell

	// dirty means the serialised frame is stale. Cleared by frame().
	dirty bool
	// writes counts set() calls. Instrumentation for the repaint tests; it is
	// never read by the renderer itself.
	writes int

	sgrCache map[pane.Style]string
	cached   string
}

// scell is one buffered cell.
//
// cont marks the right-hand half of a wide (CJK, emoji) cluster. Per
// [pane.Cell], a zero-width cell is "the right half of my left neighbour" and
// MUST NOT be painted: the serialiser emits nothing for it, because the wide
// cluster to its left already occupies both columns. Emitting a space there is
// the classic off-by-one that shifts the rest of the row and tears the border
// off the next pane.
type scell struct {
	ch   string
	st   pane.Style
	cont bool
}

func newScreen(w, h int) *screen {
	s := &screen{sgrCache: map[pane.Style]string{}}
	s.resize(w, h)
	return s
}

// resize reallocates the buffer. Everything is blanked and the whole frame is
// dirty, which is correct: nothing about the old contents is addressable any
// more.
func (s *screen) resize(w, h int) {
	if w < 0 {
		w = 0
	}
	if h < 0 {
		h = 0
	}
	if s.w == w && s.h == h {
		return
	}
	s.w, s.h = w, h
	s.cells = make([]scell, w*h)
	s.dirty = true
}

// size reports the buffer's dimensions.
func (s *screen) size() (int, int) { return s.w, s.h }

func (s *screen) inBounds(x, y int) bool { return x >= 0 && y >= 0 && x < s.w && y < s.h }

// at returns the buffered cell. Out of bounds is the zero cell, never a panic:
// paint code races a resize constantly, exactly as [pane.PaneBackend.Cell] says.
func (s *screen) at(x, y int) scell {
	if !s.inBounds(x, y) {
		return scell{}
	}
	return s.cells[y*s.w+x]
}

// set writes one cell. It counts the write whether or not the content changed —
// the thing being measured is "did we ask the backend for this cell and copy it
// in", and an unchanged cell that was still copied is still a cell we paid for.
func (s *screen) set(x, y int, c scell) {
	if !s.inBounds(x, y) {
		return
	}
	s.writes++
	i := y*s.w + x
	if s.cells[i] != c {
		s.cells[i] = c
		s.dirty = true
	}
}

// fill writes c across a region, clipped to the buffer.
func (s *screen) fill(r pane.Region, c scell) {
	for y := r.Y; y < r.Y+r.Height; y++ {
		for x := r.X; x < r.X+r.Width; x++ {
			s.set(x, y, c)
		}
	}
}

// clear blanks the whole buffer.
func (s *screen) clear() { s.fill(pane.Region{Width: s.w, Height: s.h}, scell{}) }

// writeText lays plain text out at x,y in one style, clipped to maxWidth cells
// and to the buffer. It measures in CELLS (width.go), so a CJK label in a border
// cannot overflow its pane.
func (s *screen) writeText(x, y int, text string, st pane.Style, maxWidth int) {
	if maxWidth <= 0 {
		return
	}
	text = truncate(text, maxWidth)
	col := x
	for _, g := range cells(text) {
		w := displayWidth(g)
		if col+w > x+maxWidth {
			return
		}
		switch w {
		case 0:
			continue
		case 1:
			s.set(col, y, scell{ch: g, st: st})
		default:
			s.set(col, y, scell{ch: g, st: st})
			s.set(col+1, y, scell{st: st, cont: true})
		}
		col += w
	}
}

// cells splits a string into one entry per CLUSTER, each entry being the whole
// grapheme cluster that starts at that display column.
//
// It goes through x/ansi's Cut, which is the same grapheme- and wide-aware
// cutter width.go uses, so there is exactly one notion of "one cell" in the
// renderer. An empty result from a one-cell cut means the cluster at that column
// is wide, and the two-cell cut takes it whole. The implementation is quadratic
// in the string's width, which is fine for what it is used on — border labels
// and the status line, never pane content, which comes from the backend already
// split into cells.
func cells(s string) []string {
	w := displayWidth(s)
	out := make([]string, 0, w)
	for i := 0; i < w; {
		g := ansi.Cut(s, i, i+1)
		if g == "" {
			g = ansi.Cut(s, i, i+2)
			if g == "" {
				return out
			}
			out = append(out, g)
			i += 2
			continue
		}
		out = append(out, g)
		i++
	}
	return out
}

// cursorOverlay is where the terminal cursor is drawn, if anywhere.
//
// It is an OVERLAY, not a buffered cell: a moving cursor must not cost cell
// writes, because the cursor moves on every keystroke and a pane that is only
// blinking is still a quiet pane. frame() reverses the style of the cell under
// it at serialise time.
type cursorOverlay struct {
	x, y    int
	visible bool
}

// frame serialises the buffer, caching the result until something marks the
// buffer dirty. A quiet pane therefore costs no cell writes AND no string
// building.
func (s *screen) frame(cur cursorOverlay) string {
	if !s.dirty && s.cached != "" {
		return s.cached
	}
	var b strings.Builder
	b.Grow(s.w*s.h + s.h*8)
	for y := 0; y < s.h; y++ {
		if y > 0 {
			b.WriteByte('\n')
		}
		var last pane.Style
		open := false
		for x := 0; x < s.w; x++ {
			c := s.cells[y*s.w+x]
			if c.cont {
				if x > 0 && displayWidth(s.cells[y*s.w+x-1].ch) >= 2 {
					continue
				}
				// A continuation with no wide cluster to its left. Emitting
				// nothing for it, as the loop does for a real one, would make
				// this row one cell narrower than the viewport — and a short
				// row does not mis-draw one pane, it wraps and shifts every row
				// below it for the rest of the session.
				//
				// It is reachable from a backend that changes a wide cluster to
				// a narrow one and damages only the cluster's own column.
				// [pane.Region] forbids under-reporting, so that backend is
				// wrong; the renderer still may not amplify its one-cell bug
				// into a corrupt screen. A space is the local, visible answer.
				c = scell{st: c.st}
			}
			st := c.st
			if cur.visible && cur.x == x && cur.y == y {
				st.Attrs ^= pane.AttrReverse
			}
			if !open || st != last {
				b.WriteString(s.sgr(st))
				last, open = st, true
			}
			if c.ch == "" {
				b.WriteByte(' ')
			} else {
				b.WriteString(c.ch)
			}
		}
		if open {
			b.WriteString("\x1b[0m")
		}
	}
	s.cached = b.String()
	s.dirty = false
	return s.cached
}

// resetWrites zeroes the instrumentation counter and returns what it was.
func (s *screen) resetWrites() int {
	n := s.writes
	s.writes = 0
	return n
}

// sgr renders a style as ONE absolute escape sequence, always starting from a
// reset.
//
// Absolute rather than differential is deliberate. A differential encoder has to
// know how to turn every attribute back off, and the attribute hv cannot turn
// off reliably across terminals is the one that then bleeds down the rest of the
// row and across the next pane's border. Starting each run from 0 costs a few
// bytes and cannot bleed. bubbletea writes the frame through
// colorprofile.Writer, which downsamples truecolor and strips colour entirely
// under NO_COLOR, so emitting SGR here does not bypass the degradation path that
// view.go's lipgloss styles use.
func (s *screen) sgr(st pane.Style) string {
	if v, ok := s.sgrCache[st]; ok {
		return v
	}
	v := buildSGR(st)
	s.sgrCache[st] = v
	return v
}

func buildSGR(st pane.Style) string {
	if st == (pane.Style{}) {
		return "\x1b[0m"
	}
	p := make([]string, 0, 12)
	p = append(p, "0")
	if st.Attrs&pane.AttrBold != 0 {
		p = append(p, "1")
	}
	if st.Attrs&pane.AttrFaint != 0 {
		p = append(p, "2")
	}
	if st.Attrs&pane.AttrItalic != 0 {
		p = append(p, "3")
	}
	if st.Attrs&pane.AttrBlink != 0 {
		p = append(p, "5")
	}
	if st.Attrs&pane.AttrReverse != 0 {
		p = append(p, "7")
	}
	if st.Attrs&pane.AttrConceal != 0 {
		p = append(p, "8")
	}
	if st.Attrs&pane.AttrStrikethrough != 0 {
		p = append(p, "9")
	}
	switch st.Underline {
	case pane.UnderlineNone:
	case pane.UnderlineSingle:
		p = append(p, "4")
	case pane.UnderlineDouble:
		p = append(p, "4:2")
	case pane.UnderlineCurly:
		p = append(p, "4:3")
	case pane.UnderlineDotted:
		p = append(p, "4:4")
	case pane.UnderlineDashed:
		p = append(p, "4:5")
	}
	p = appendColor(p, st.Fg, 38)
	p = appendColor(p, st.Bg, 48)
	if st.Underline != pane.UnderlineNone {
		p = appendColor(p, st.UnderlineColor, 58)
	}
	return "\x1b[" + strings.Join(p, ";") + "m"
}

func appendColor(p []string, c pane.Color, base int) []string {
	switch c.Kind {
	case pane.ColorDefault:
		// Deliberately nothing. ColorDefault is "whatever the renderer's
		// default is" and the leading 0 already said that; emitting 39/49 would
		// be the same thing one sequence later, and emitting black would be the
		// bug pane.ColorDefault's doc comment forbids.
		return p
	case pane.ColorIndexed:
		return append(p, strconv.Itoa(base)+";5;"+strconv.Itoa(int(c.Index)))
	case pane.ColorRGB:
		return append(p, strconv.Itoa(base)+";2;"+
			strconv.Itoa(int(c.R))+";"+strconv.Itoa(int(c.G))+";"+strconv.Itoa(int(c.B)))
	}
	return p
}
