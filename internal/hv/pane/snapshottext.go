package pane

import "strings"

// SnapshotText returns a snapshot's visible grid as plain text, one string per
// row, top row first, trailing blanks trimmed.
//
// It is for READING a screen, not repainting one: styles, links and the cursor
// are dropped. That is exactly what state classification wants — the harness
// rules match on the words at the bottom of an agent's screen ("Do you want to
// proceed?", "esc to interrupt"), and a snapshot is the one form of a pane's
// screen that both an in-process Manager and a remote one can hand over.
func SnapshotText(s *Snapshot) []string {
	if s == nil {
		return nil
	}
	return RowsText(s.Grid)
}

// RowsText is [SnapshotText] for any run of rows — the grid or the scrollback.
func RowsText(rows []Row) []string {
	out := make([]string, 0, len(rows))
	var b strings.Builder
	for _, row := range rows {
		b.Reset()
		for _, run := range row.Runs {
			n := run.N
			if n < 1 {
				n = 1
			}
			c := run.Cell.Content
			if c == "" {
				c = " "
			}
			for i := 0; i < n; i++ {
				b.WriteString(c)
			}
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	return out
}
