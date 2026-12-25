package agentapi

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/respond"
)

// Screen is what [API.Peek] returns: an agent's screen as it is right now.
type Screen struct {
	Schema int   `json:"schema"`
	Agent  Agent `json:"agent"`
	Cols   int   `json:"cols"`
	Rows   int   `json:"rows"`
	// Cursor is the cursor's cell, zero-based, on the visible screen.
	Cursor    Cursor `json:"cursor"`
	AltScreen bool   `json:"altScreen"`
	// Scrollback is the history above the screen, oldest first, only when it
	// was asked for. Lines is the visible screen, top row first, with trailing
	// blank rows removed.
	Scrollback []string `json:"scrollback,omitempty"`
	Lines      []string `json:"lines"`
	// Prompt is what the agent is asking, when a harness rule read a prompt on
	// the screen: the kind, the prompt line, the numbered options. Absent when
	// the agent is not blocked or no manifest can read its screen.
	Prompt *Prompt `json:"prompt,omitempty"`
	// ANSI is the same rows with their colours and attributes as SGR escape
	// sequences, only when asked for (-ansi).
	ANSI []string `json:"ansi,omitempty"`
	// Grep is the result of a search, only when one was asked for (-grep).
	Grep *Grep `json:"grep,omitempty"`
}

// Grep is a search over an agent's screen and history.
type Grep struct {
	Pattern string `json:"pattern"`
	Regex   bool   `json:"regex"`
	// Searched is how many lines were read: history then the screen.
	Searched int         `json:"searched"`
	Matches  []GrepMatch `json:"matches"`
	// Capped is true when the search stopped at [GrepMax] matches.
	Capped bool `json:"capped,omitempty"`
}

// GrepMatch is one hit. Lines are numbered from the top row of the visible
// screen: 0 is that row, 1 the next, and -1 the line of history just above the
// screen, so a number means the same line however much history was read.
// Columns are cells (a wide character is two), EndCol exclusive; EndLine is
// past Line only for a match across a soft wrap. Text is the whole line the
// match starts on.
type GrepMatch struct {
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	EndLine int    `json:"endLine"`
	EndCol  int    `json:"endCol"`
	Text    string `json:"text"`
}

// GrepHistory is how much history a search reads when the caller does not say:
// the same 10,000 lines copy mode reads.
const GrepHistory = 10000

// GrepMax caps the matches one search returns.
const GrepMax = 1000

// GrepQuery is the search a pattern makes, checked: smart case (any upper-case
// letter makes it exact), literal unless regex.
func GrepQuery(pattern string, regex bool) (pane.Query, error) {
	q := pane.Query{Pattern: pattern, Regex: regex, Max: GrepMax + 1}
	if _, err := pane.NewMatcher(q); err != nil {
		return q, err
	}
	return q, nil
}

// Cursor is a cell position.
type Cursor struct {
	X       int  `json:"x"`
	Y       int  `json:"y"`
	Visible bool `json:"visible"`
}

// Prompt is a blocked agent's question, as the harness manifest read it.
type Prompt struct {
	Kind    string           `json:"kind,omitempty"`
	Text    string           `json:"text,omitempty"`
	Options []respond.Option `json:"options,omitempty"`
	Reason  string           `json:"reason"`
}

// PeekOptions shapes [API.Peek].
type PeekOptions struct {
	// Scrollback is how many lines of history above the screen to include.
	Scrollback int
	// Lines, when > 0, keeps only the last Lines lines of scrollback+screen.
	Lines int
	// ANSI also renders the rows with their styles.
	ANSI bool
	// Grep searches the screen and the history above it (Scrollback lines of
	// it, or [GrepHistory] when Scrollback is 0) and returns the matches in
	// [Screen].Grep. Lines does not narrow the search. The alternate screen is
	// never searched. Regex makes Grep a regular expression.
	Grep  string
	Regex bool
}

// Peek reads an agent's screen without attaching to it. It changes nothing:
// it is one session.list and one snapshot.fetch.
func (a *API) Peek(ctx context.Context, ref string, o PeekOptions) (Screen, error) {
	var q pane.Query
	fetch := o.Scrollback
	if o.Grep != "" {
		var err error
		if q, err = GrepQuery(o.Grep, o.Regex); err != nil {
			return Screen{}, fmt.Errorf("grep: %w", err)
		}
		if fetch == 0 {
			fetch = GrepHistory
		}
	}
	r, err := a.readRef(ctx, ref, fetch)
	if err != nil {
		return Screen{}, err
	}
	out := Screen{Schema: Schema, Agent: r.agent, Lines: []string{}}
	if r.snap == nil {
		return out, fmt.Errorf("peek %s: %s", r.agent.Name, r.agent.Why)
	}
	s := r.snap
	out.Cols, out.Rows, out.AltScreen = s.Cols, s.Rows, s.AltScreen
	out.Cursor = Cursor{X: s.Cursor.X, Y: s.Cursor.Y, Visible: !s.Cursor.Hidden}

	if o.Grep != "" {
		out.Grep = grepSnapshot(s, s.Grid[:len(r.lines)], q, fetch)
	}

	var sbRows []pane.Row
	if o.Scrollback > 0 && len(s.Scrollback) > 0 {
		sbRows = s.Scrollback
		if len(sbRows) > o.Scrollback {
			sbRows = sbRows[len(sbRows)-o.Scrollback:]
		}
	}
	// Trailing blank rows of the screen go; the screen's rows that remain and
	// the scrollback are then cut to the last o.Lines together.
	grid := s.Grid[:len(r.lines)]
	if o.Lines > 0 {
		if len(grid) >= o.Lines {
			grid, sbRows = grid[len(grid)-o.Lines:], nil
		} else if keep := o.Lines - len(grid); len(sbRows) > keep {
			sbRows = sbRows[len(sbRows)-keep:]
		}
	}
	out.Lines = rowsText(grid, s.Cols)
	if len(sbRows) > 0 {
		out.Scrollback = rowsText(sbRows, s.Cols)
	}
	if o.ANSI {
		for _, row := range sbRows {
			out.ANSI = append(out.ANSI, RowANSI(row, s.Cols))
		}
		for _, row := range grid {
			out.ANSI = append(out.ANSI, RowANSI(row, s.Cols))
		}
	}

	if r.agent.Harness != "" && !r.agent.Exited && len(r.lines) > 0 {
		lines := r.lines
		pk := &respond.Peeker{Registry: a.registry(), Screen: func(context.Context, fleet.Session) ([]string, bool) { return lines, true }}
		if got, err := pk.Peek(ctx, fleet.Session{ID: r.agent.ID, Harness: r.agent.Harness, State: fleet.State(r.agent.State)}); err == nil &&
			got.Blocked && got.Source == respond.SourceScreen {
			out.Prompt = &Prompt{Kind: got.Kind, Text: got.Prompt, Options: got.Options, Reason: got.Reason}
		}
	}
	return out, nil
}

// grepSnapshot searches up to history lines of s's scrollback, then grid.
//
// The grid is searched on the alternate screen too. Copy mode leaves it out,
// because there it would mix a full-screen program's redraw into history; but
// peek's grep answers "is this on the agent's screen", and an agent CLI that
// draws on the alternate screen (Claude Code does) has everything that matters
// there. A frame is searched as it is now, never added to history.
func grepSnapshot(s *pane.Snapshot, grid []pane.Row, q pane.Query, history int) *Grep {
	sb := s.Scrollback
	if len(sb) > history {
		sb = sb[len(sb)-history:]
	}
	g := &Grep{Pattern: q.Pattern, Regex: q.Regex, Searched: len(sb) + len(grid), Matches: []GrepMatch{}}
	m, err := pane.NewMatcher(q)
	if err != nil {
		return g
	}
	hits := m.Search(sb, s.Cols, -len(sb), nil)
	hits = m.Search(grid, s.Cols, 0, hits)
	if len(hits) > GrepMax {
		hits, g.Capped = hits[:GrepMax], true
	}
	for _, h := range hits {
		var row pane.Row
		if h.Line < 0 {
			row = sb[len(sb)+h.Line]
		} else {
			row = grid[h.Line]
		}
		g.Matches = append(g.Matches, GrepMatch{
			Line: h.Line, Col: h.Col, EndLine: h.EndLine, EndCol: h.EndCol,
			Text: rowsText([]pane.Row{row}, s.Cols)[0],
		})
	}
	return g
}

// ScreenText renders a snapshot's visible grid as plain text, one string per
// row, trailing spaces trimmed. Unlike pane.SnapshotText it honours the
// wide-cell rule: a zero-width cell is the right half of its left neighbour
// and paints nothing, so a CJK or emoji row reads as it looks.
func ScreenText(s *pane.Snapshot) []string {
	if s == nil {
		return nil
	}
	return rowsText(s.Grid, s.Cols)
}

// shownText is ScreenText with every cell drawn faint left blank (as many
// spaces as the cell is wide), row for row. It is what the harness's
// [prompt_box] reading wants as "shown": agents draw placeholders and
// suggested prompts faint, and a person's own typing is never faint.
func shownText(s *pane.Snapshot) []string {
	if s == nil {
		return nil
	}
	return rowsTextAs(s.Grid, s.Cols, true)
}

func rowsText(rows []pane.Row, cols int) []string { return rowsTextAs(rows, cols, false) }

func rowsTextAs(rows []pane.Row, cols int, blankFaint bool) []string {
	out := make([]string, 0, len(rows))
	var b strings.Builder
	for _, row := range rows {
		b.Reset()
		for _, c := range rowCells(row, cols) {
			switch {
			case c.Content == "" && c.Width == 0:
			case c.Content == "":
				b.WriteByte(' ')
			case blankFaint && c.Style.Attrs&pane.AttrFaint != 0:
				b.WriteString(strings.Repeat(" ", max(c.Width, 1)))
			default:
				b.WriteString(c.Content)
			}
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	return out
}

// rowCells expands a row. A scrollback row may be wider than today's grid (the
// pane was resized), so width is the larger of cols and the row's own width.
func rowCells(row pane.Row, cols int) []pane.Cell {
	if w := row.Width(); w > cols {
		cols = w
	}
	cells := row.Cells(cols)
	// Trailing default blanks are padding, not content.
	end := len(cells)
	for end > 0 && cells[end-1] == (pane.Cell{}) {
		end--
	}
	return cells[:end]
}

// RowANSI renders one row with SGR sequences: each change of style emits a
// full reset-and-set, and the row ends with a reset, so every row stands alone.
// Hyperlinks are not reproduced.
func RowANSI(row pane.Row, cols int) string {
	var (
		b    strings.Builder
		cur  pane.Style
		open bool
	)
	cells := rowCells(row, cols)
	// Unstyled trailing blanks are padding, as in the plain-text form.
	for len(cells) > 0 {
		c := cells[len(cells)-1]
		if (c.Content == "" || c.Content == " ") && c.Style == (pane.Style{}) {
			cells = cells[:len(cells)-1]
			continue
		}
		break
	}
	for _, c := range cells {
		if c.Content == "" && c.Width == 0 {
			continue
		}
		if c.Style != cur || !open {
			if c.Style != (pane.Style{}) || open {
				b.WriteString(sgr(c.Style))
				open = c.Style != (pane.Style{})
			}
			cur = c.Style
		}
		if c.Content == "" {
			b.WriteByte(' ')
		} else {
			b.WriteString(c.Content)
		}
	}
	if open {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}

func sgr(s pane.Style) string {
	parts := []string{"0"}
	for _, a := range []struct {
		bit  pane.Attr
		code string
	}{
		{pane.AttrBold, "1"}, {pane.AttrFaint, "2"}, {pane.AttrItalic, "3"},
		{pane.AttrBlink, "5"}, {pane.AttrReverse, "7"}, {pane.AttrConceal, "8"},
		{pane.AttrStrikethrough, "9"},
	} {
		if s.Attrs&a.bit != 0 {
			parts = append(parts, a.code)
		}
	}
	if s.Underline != pane.UnderlineNone {
		parts = append(parts, "4")
	}
	parts = append(parts, colorSGR(s.Fg, 30, 90, 38)...)
	parts = append(parts, colorSGR(s.Bg, 40, 100, 48)...)
	return "\x1b[" + strings.Join(parts, ";") + "m"
}

func colorSGR(c pane.Color, base, bright, ext int) []string {
	switch c.Kind {
	case pane.ColorIndexed:
		switch {
		case c.Index < 8:
			return []string{strconv.Itoa(base + int(c.Index))}
		case c.Index < 16:
			return []string{strconv.Itoa(bright + int(c.Index) - 8)}
		}
		return []string{strconv.Itoa(ext), "5", strconv.Itoa(int(c.Index))}
	case pane.ColorRGB:
		return []string{strconv.Itoa(ext), "2", strconv.Itoa(int(c.R)), strconv.Itoa(int(c.G)), strconv.Itoa(int(c.B))}
	}
	return nil
}
