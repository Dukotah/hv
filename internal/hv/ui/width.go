package ui

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// Display width, not byte length and not rune count.
//
// Why this file exists: `claude --bg "<prompt>"` names a background session after
// its entire prompt, so a real session on this machine is called
//
//	"Use the AskUserQuestion tool to ask me whether I prefer the color red or
//	 blue. Ask only that one question and wait for my answer. Do nothing else."
//
// — 140 characters in a column budgeted for ~20. Cutting that by rune count is
// wrong twice over: a CJK or emoji name occupies two cells per rune, so a
// rune-counted cut overflows the column and wraps the row; and a naive byte cut
// can land inside a multi-byte rune or a grapheme cluster and emit a replacement
// char. Every cut and pad in the renderer goes through here.
//
// x/ansi (already a direct dependency, used by bubbletea and lipgloss) does the
// measuring: StringWidth is grapheme-cluster aware and East-Asian-wide aware, and
// Truncate/Wrap cut on cluster boundaries while skipping over ANSI sequences.
//
// Rule that still holds (roadmap note 1f): truncate the PLAIN text, then style
// it. These helpers are ANSI-safe, but a styled string cut to width loses its
// trailing reset only if the cutter drops it, and nothing here guarantees the
// reset survives. Cut first, render second.

// ellipsis is one cell wide, which is what makes the budget arithmetic below
// exact rather than approximate.
const ellipsis = "…"

// displayWidth is the number of terminal cells s occupies.
func displayWidth(s string) int { return ansi.StringWidth(s) }

// truncate shortens s so it occupies at most w cells, ellipsising when it had to
// cut. It never splits a rune or a grapheme cluster, and it counts a wide (CJK,
// emoji) cluster as the two cells it really takes.
//
//	truncate("truncate me", 5) == "trun…"
//	truncate("日本語のとても長い名前", 6) == "日本…"   (2 cells per rune)
//	truncate("short", 10) == "short"      (no ellipsis when it fits)
func truncate(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if displayWidth(s) <= w {
		return s
	}
	if w == 1 {
		// No room for content and a marker both; the marker is the more useful
		// of the two, because it says "there is more here".
		return ellipsis
	}
	return ansi.Truncate(s, w, ellipsis)
}

// padRight pads s with spaces to exactly w cells, measuring in cells so that a
// column of CJK names still lines up. A string already wider than w is returned
// unchanged — callers truncate first.
func padRight(s string, w int) string {
	n := w - displayWidth(s)
	if n <= 0 {
		return s
	}
	return s + strings.Repeat(" ", n)
}

// wrapPlain word-wraps unstyled text to width cells, breaking words that are
// themselves too long (a 140-character session name has no spaces to break at
// when it is a path, so refusing to hard-break would overflow).
func wrapPlain(s string, width int) []string {
	if width <= 0 {
		return []string{""}
	}
	wrapped := ansi.Wrap(strings.TrimSpace(s), width, "")
	if strings.TrimSpace(wrapped) == "" {
		return []string{""}
	}
	return strings.Split(wrapped, "\n")
}

// wrapLimit is wrapPlain capped at max lines, with the last line ellipsised when
// text was dropped. Used by the detail pane, which shows the full name but may
// not spend the whole pane on it.
func wrapLimit(s string, width, max int) []string {
	lines := wrapPlain(s, width)
	if max < 1 {
		max = 1
	}
	if len(lines) <= max {
		return lines
	}
	lines = lines[:max]
	lines[max-1] = truncate(lines[max-1]+" "+ellipsis, width)
	return lines
}
