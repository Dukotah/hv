package ui

import (
	"fmt"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Search in copy mode (#48).
//
// `/` and `?` open a one-line prompt on the status row; enter runs the search
// over the frozen snapshot copy mode is already showing, so a search sees
// exactly the text on screen and never races the agent. The matching is
// pane.Matcher's: literal by default, smart case, ctrl+r for a regular
// expression, wrapped rows rejoined, wide cells counted as two columns. `n`
// steps the way the search went and `N` the other way, wrapping at either end
// and saying so. Every match on screen is underlined; the current one is also
// bold on amber and sits on the cursor line.
//
// The search runs once per enter, not per keystroke and never per frame: a
// frame only looks up the matches of the rows it paints.

// maxFindMatches caps one search. Past it the count reads "10000+": a single
// letter over a full ring is millions of hits and no one steps through them.
const maxFindMatches = 10000

type scrollFind struct {
	// The prompt, while it is open.
	editing bool
	input   []rune
	regex   bool
	back    bool // ? rather than /: the prompt's direction, then the search's

	// The search that last ran.
	query   pane.Query
	matches []pane.Match
	idx     int    // the current match, or -1
	note    string // what the last step has to say: wrapped, no match, a bad regex
}

var (
	styFindHit = lipgloss.NewStyle().Underline(true).Foreground(colBlocked)
	styFindCur = lipgloss.NewStyle().Underline(true).Bold(true).Foreground(colInk).Background(colBlocked)
)

// scrollFromSnapshot is what copy mode keeps of a snapshot: the history and the
// screen as text lines and as rows, trailing blank lines dropped.
func scrollFromSnapshot(sid session.ID, p session.PaneID, snap *pane.Snapshot) scrollMsg {
	rows := make([]pane.Row, 0, len(snap.Scrollback)+len(snap.Grid))
	rows = append(append(rows, snap.Scrollback...), snap.Grid...)
	lines := make([]string, len(rows))
	for i := range rows {
		lines[i] = rowPlain(&rows[i])
	}
	for len(lines) > 1 && lines[len(lines)-1] == "" {
		lines, rows = lines[:len(lines)-1], rows[:len(rows)-1]
	}
	searchable := len(rows)
	if snap.AltScreen {
		// An alt-screen frame is a program's redraw, not history: shown, never
		// searched.
		searchable = min(len(snap.Scrollback), len(rows))
	}
	return scrollMsg{sid: sid, pane: p, lines: lines, rows: rows, cols: snap.Cols, searchable: searchable}
}

// rowPlain is a row as text, trailing blanks trimmed. A zero-width cell under
// a wide neighbour is its right half and adds nothing, so a CJK line reads (and
// copies) as it looks rather than with a space after every character.
func rowPlain(r *pane.Row) string {
	var b strings.Builder
	forCells(r, func(col int, c *pane.Cell, w int) bool {
		if c.Content == "" {
			b.WriteByte(' ')
		} else {
			b.WriteString(c.Content)
		}
		return true
	})
	return strings.TrimRight(b.String(), " ")
}

// forCells walks the cells of a row that paint, with their column and width,
// until fn returns false.
func forCells(r *pane.Row, fn func(col int, c *pane.Cell, w int) bool) {
	col, cover := 0, 0
	for ri := range r.Runs {
		run := &r.Runs[ri]
		c := &run.Cell
		for n := 0; n < run.N; n++ {
			if cover > 0 {
				cover--
				if c.Width == 0 && c.Content == "" {
					col++
					continue
				}
			}
			w := max(c.Width, 1)
			if !fn(col, c, w) {
				return
			}
			cover = w - 1
			col++
		}
	}
}

// openFind opens the prompt. The last search's regex setting carries over, and
// its matches stay highlighted until a new search replaces them.
func (sv *scrollView) openFind(back bool) {
	if sv.find == nil {
		sv.find = &scrollFind{idx: -1}
	}
	f := sv.find
	f.editing, f.back, f.input, f.note = true, back, f.input[:0], ""
}

// findOpen reports whether keys go to the search prompt.
func (sv *scrollView) findOpen() bool { return sv != nil && sv.find != nil && sv.find.editing }

// findKey is one key typed into the search prompt.
func (pv *paneView) findKey(k tea.KeyPressMsg) (paneAction, tea.Cmd) {
	sv := pv.copy
	f := sv.find
	switch k.String() {
	case "esc", "ctrl+c", "ctrl+g":
		f.editing = false
	case "enter":
		f.editing = false
		pat := string(f.input)
		if pat == "" {
			// Enter on an empty prompt repeats the last search, as in less and vim.
			pat = f.query.Pattern
		}
		if pat != "" {
			sv.runFind(pane.Query{Pattern: pat, Regex: f.regex, Max: maxFindMatches}, pv.scrollPage())
		}
	case "backspace", "ctrl+h":
		if len(f.input) == 0 {
			f.editing = false
		} else {
			f.input = f.input[:len(f.input)-1]
		}
	case "ctrl+u":
		f.input = f.input[:0]
	case "ctrl+r":
		f.regex = !f.regex
	default:
		key := k.Key()
		if key.Mod&(tea.ModCtrl|tea.ModAlt) != 0 {
			break
		}
		if t := key.Text; t != "" {
			f.input = append(f.input, []rune(t)...)
		} else if k.String() == "space" {
			f.input = append(f.input, ' ')
		}
	}
	return paneStay, nil
}

// runFind searches the snapshot and moves to the first match in the prompt's
// direction from the cursor line, the cursor line included.
func (sv *scrollView) runFind(q pane.Query, page int) {
	f := sv.find
	f.query, f.idx, f.note = q, -1, ""
	m, err := pane.NewMatcher(q)
	if err != nil {
		f.matches = f.matches[:0]
		f.note = "bad pattern: " + err.Error()
		return
	}
	rows := sv.rows[:min(sv.searchable, len(sv.rows))]
	f.matches = m.Search(rows, sv.cols, 0, f.matches[:0])
	if len(f.matches) == 0 {
		f.note = "no match for " + q.Pattern
		if sv.searchable < len(sv.rows) {
			// Short: it has to fit the status row beside the line count.
			f.note = "no match (alt screen is not searched)"
		}
		return
	}
	n := len(f.matches)
	if f.back {
		// The last match that starts on or above the cursor line.
		i := sort.Search(n, func(j int) bool { return f.matches[j].Line > sv.cur }) - 1
		if i < 0 {
			i, f.note = n-1, "wrapped to the newest match"
		}
		f.idx = i
	} else {
		i := sort.Search(n, func(j int) bool { return f.matches[j].Line >= sv.cur })
		if i == n {
			i, f.note = 0, "wrapped to the oldest match"
		}
		f.idx = i
	}
	sv.showMatch(page)
}

// stepFind is n (back=false) or N (back=true), relative to the search's own
// direction.
func (sv *scrollView) stepFind(back bool, page int) {
	f := sv.find
	if f == nil || f.query.Pattern == "" {
		sv.find = &scrollFind{idx: -1, note: "no search yet: / or ? starts one"}
		return
	}
	f.note = ""
	n := len(f.matches)
	if n == 0 {
		f.note = "no match for " + f.query.Pattern
		return
	}
	older := f.back != back // towards line 0
	if older {
		f.idx--
		if f.idx < 0 {
			f.idx, f.note = n-1, "wrapped to the newest match"
		}
	} else {
		f.idx++
		if f.idx >= n {
			f.idx, f.note = 0, "wrapped to the oldest match"
		}
	}
	sv.showMatch(page)
}

// showMatch puts the cursor on the current match and scrolls it into view,
// centred when it was off screen.
func (sv *scrollView) showMatch(page int) {
	f := sv.find
	if f.idx < 0 || f.idx >= len(f.matches) {
		return
	}
	m := f.matches[f.idx]
	sv.cur = m.Line
	if m.Line < sv.top || m.EndLine >= sv.top+page {
		sv.top = m.Line - page/2
	}
	sv.clamp(page)
}

// prompt is the status row while the prompt is open.
func (f *scrollFind) prompt() string {
	lead := "/"
	if f.back {
		lead = "?"
	}
	if f.regex {
		lead += "(regex) "
	}
	return lead + string(f.input) + "▏"
}

// status is the search's part of the status row once it has run.
func (f *scrollFind) status() string {
	if f.query.Pattern == "" {
		return f.note
	}
	var s string
	if n := len(f.matches); n > 0 && f.idx >= 0 {
		count := fmt.Sprint(n)
		if n >= maxFindMatches {
			count += "+"
		}
		s = fmt.Sprintf("%q %d of %s", f.query.Pattern, f.idx+1, count)
	}
	if f.note != "" {
		if s != "" {
			s += " · "
		}
		s += f.note
	}
	return s
}

// foundRow paints line i with its matches marked, clipped and padded to w
// cells. ok is false when no match touches the line, and the caller paints it
// the plain way.
func (sv *scrollView) foundRow(i, w int, base lipgloss.Style) (string, bool) {
	f := sv.find
	if f == nil || len(f.matches) == 0 || i >= len(sv.rows) {
		return "", false
	}
	ms := f.matches
	// Matches are in order and never overlap, so EndLine never decreases.
	k := sort.Search(len(ms), func(j int) bool { return ms[j].EndLine >= i })
	if k == len(ms) || ms[k].Line > i {
		return "", false
	}
	var out, seg strings.Builder
	kind, used := 0, 0 // 0 plain, 1 a match, 2 the current match
	flush := func() {
		if seg.Len() == 0 {
			return
		}
		switch kind {
		case 1:
			out.WriteString(styFindHit.Render(seg.String()))
		case 2:
			out.WriteString(styFindCur.Render(seg.String()))
		default:
			out.WriteString(base.Render(seg.String()))
		}
		seg.Reset()
	}
	forCells(&sv.rows[i], func(col int, c *pane.Cell, cw int) bool {
		if col+cw > w {
			return false
		}
		for k < len(ms) && (ms[k].EndLine < i || (ms[k].EndLine == i && ms[k].EndCol <= col)) {
			k++
		}
		want := 0
		if k < len(ms) && (ms[k].Line < i || (ms[k].Line == i && ms[k].Col <= col)) {
			want = 1
			if k == f.idx {
				want = 2
			}
		}
		if want != kind {
			flush()
			kind = want
		}
		// Pad any gap the walk skipped (a continuation cell's column).
		for ; used < col; used++ {
			seg.WriteByte(' ')
		}
		if c.Content == "" {
			seg.WriteByte(' ')
		} else {
			seg.WriteString(c.Content)
		}
		used = col + cw
		return true
	})
	if used < w {
		if kind != 0 {
			flush()
			kind = 0
		}
		seg.WriteString(strings.Repeat(" ", w-used))
	}
	flush()
	return out.String(), true
}
