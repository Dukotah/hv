package ui

import (
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/pane"
)

// A float is a rectangle drawn over a frame the Console has already rendered,
// with the frame underneath still visible around it and still updating.
//
// Its first user is the overseer panel (overseer.go), which floats a live pane
// over the Inbox. Issue #70 (floating panes over the tiled layout) is the
// general case, and this file is kept free of anything overseer-specific so
// that it can grow into it: placing a rectangle on a screen, and painting one
// rendered frame over another. What is drawn INSIDE the rectangle is the
// caller's: the overseer panel draws an ordinary paneView there, at the
// float's size, so a float pane is the same pane view with the same input
// path, not a second renderer.
//
// Two rules, both from the rest of this package:
//
//   - Measure in cells (width.go). A wide cluster that straddles the float's
//     edge is cut, never allowed to push the float a column to the right: a
//     row one cell too wide wraps and shifts every row below it.
//   - Degrade, never overlap into mush. A screen too small for the float says
//     so (place reports false) and the caller decides what to show instead.

// floatAnchor is the screen edge a float is attached to.
type floatAnchor uint8

const (
	// floatRight takes the right-hand side of the body, full height between
	// the rows it must not cover. What is underneath keeps its left columns.
	floatRight floatAnchor = iota
	// floatBottom takes the bottom of the body, full width.
	floatBottom
)

// floatSpec says where a float goes and how far it may shrink.
type floatSpec struct {
	anchor floatAnchor
	// pct is the float's share of the anchored axis, in percent: of the width
	// for floatRight, of the body's height for floatBottom.
	pct int
	// top and bottom are rows the float never covers: the header that says
	// which screen this is, and the footer with the counts.
	top, bottom int
	// keep is how much of what is underneath must stay visible beside (or
	// above) the float, in cells. When the float would leave less, it gives up
	// the space; when it would then be narrower than minW (or shorter than
	// minH) it takes the whole axis instead, because a float that is too small
	// to use is worse than one that covers the list for a moment.
	keep int
	// minW and minH are the smallest float worth drawing, border included.
	minW, minH int
}

// place returns the float's rectangle on a w x h screen, or false when even the
// degraded layout does not fit, in which case nothing should be drawn.
func (s floatSpec) place(w, h int) (pane.Region, bool) {
	body := h - s.top - s.bottom
	if w < s.minW || body < s.minH {
		return pane.Region{}, false
	}
	switch s.anchor {
	case floatBottom:
		fh := body * s.pct / 100
		if body-fh < s.keep {
			fh = body - s.keep
		}
		if fh < s.minH {
			fh = body
		}
		return pane.Region{X: 0, Y: s.top + body - fh, Width: w, Height: fh}, true
	default:
		fw := w * s.pct / 100
		if w-fw < s.keep {
			fw = w - s.keep
		}
		if fw < s.minW {
			fw = w
		}
		return pane.Region{X: w - fw, Y: s.top, Width: fw, Height: body}, true
	}
}

// overlay paints over, a frame of r.Height rows each r.Width cells wide, onto
// base, a frame of h rows each w cells wide, with over's top-left corner at
// r.X, r.Y. Rows of base outside r are returned untouched, escapes and all.
//
// Each row is cut in cells, not bytes, and with escape sequences intact on
// both sides (x/ansi). A style left open by the part of base to the left of
// the float is closed before the float's row starts, and the float's own row
// is closed before base resumes, so neither bleeds into the other.
func overlay(base string, w, h int, over string, r pane.Region) string {
	rows := strings.Split(base, "\n")
	for len(rows) < h {
		rows = append(rows, "")
	}
	ov := strings.Split(over, "\n")
	for i := 0; i < r.Height; i++ {
		y := r.Y + i
		if y < 0 || y >= len(rows) {
			continue
		}
		line := rows[y]
		left := ansi.Truncate(line, r.X, "")
		if lw := ansi.StringWidth(left); lw < r.X {
			// A wide cluster that straddled the float's left edge was dropped:
			// a space keeps the float in its column.
			left += strings.Repeat(" ", r.X-lw)
		}
		o := ""
		if i < len(ov) {
			o = ov[i]
		}
		if ow := ansi.StringWidth(o); ow > r.Width {
			o = ansi.Truncate(o, r.Width, "")
		} else if ow < r.Width {
			o += strings.Repeat(" ", r.Width-ow)
		}
		right := ""
		if end := r.X + r.Width; end < w {
			// A cluster straddling the edge is kept whole by TruncateLeft, which
			// would make the row a cell too wide: cut one more until it fits.
			for cut := end; cut <= end+2; cut++ {
				if right = ansi.TruncateLeft(line, cut, ""); ansi.StringWidth(right) <= w-end {
					break
				}
			}
			if rw := ansi.StringWidth(right); rw < w-end {
				// The same straddling cluster on the right edge.
				right = strings.Repeat(" ", w-end-rw) + right
			}
		}
		rows[y] = left + "\x1b[0m" + o + "\x1b[0m" + right
	}
	return strings.Join(rows, "\n")
}
