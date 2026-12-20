package ui

// Package notes for internal/ui. The project-wide plan (done, next, ideas,
// non-goals) is docs/ROADMAP.md; this file keeps the rules other comments in
// this package cite by number ("roadmap note 1f"), next to the code.
//
// Guiding rule: the Console's job is to answer "who needs me?" in under a
// second. A feature that adds a glance's worth of reading cost has to buy it
// back twice over, or it does not land.
//
//  1b. The recover()s in scanOnce and in each runnerCmd/logsCmd guard a tea.Cmd
//      goroutine, where an escaping panic kills the program and leaves the
//      terminal in raw mode. Do not delete them.
//  1c. rowColumns() in view.go is the column model: name flexes between a floor
//      and a ceiling, meta is fixed, why takes the slack, and columns are
//      DROPPED rather than overflowed. Below minWidth x minHeight the console
//      renders renderCramped instead.
//  1e. Colour is never the only carrier. Blocked rows carry a " ! " cell, the
//      blocked header is a full-width inverse band, and the status bar carries
//      an "n WAITING" badge. TestBlockedIsLoudWithoutColour strips every escape
//      and asserts the Inbox is still the loudest thing on screen.
//  1f. Truncate the PLAIN text, THEN style it, and measure in CELLS, not runes
//      (width.go, via x/ansi). A styled string cut mid-escape sprays the
//      terminal; a rune count overflows on wide characters.
//  1g. Empty is four different states — never scanned, genuinely idle, every
//      source errored, filter hides everything — each with its own sentence
//      (model.emptyReason). A fifth goes there, not into a generic message.
//  2b. Embedded panes are for hv-owned sessions only. A session another process
//      owns is still handed the terminal through tea.Exec; do not regress that
//      attach path into an emulator.
//
// Geometry: real sessions are drawn from the layout tree the Mux puts in
// session.Info.Layout (treeOf). provisionalRects remains only for a daemon
// older than that field, and the status bar says "provisional" when it is used.
//
// Repaint: a frame is drawn when a visible session reports output, and only
// the panes that printed are asked for Damage (wake.go). The paneFPS tick
// remains as a floor and drives the periodic sync. Dividers move by mouse drag
// or the resize keys (divider.go).
//
// Testing posture: mapKey (keys to intents), focus.go, fuzzy.go and scan.go are
// pure; model.go holds state and emits tea.Cmds; view.go only turns state into
// strings. Every feature must land on one side of that line. If something
// needs a real terminal to test, it is in the wrong file. docs/HV.md's key
// table mirrors keys.go's `bindings`, and TestDocsKeyTableMatchesTheKeymap
// fails on drift.
