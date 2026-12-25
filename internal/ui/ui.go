// Package ui is hv's Bubble Tea console: the Inbox and the pane view.
//
// Design brief, in priority order:
//
//  1. Answer "who needs me?" in under a second, from a cold look at the screen.
//     Blocked sessions are visually loud; working ones are quiet. If the user has
//     to read carefully, this failed.
//  2. Selection must never move under the hand. The list re-polls every ~2s; rows
//     may not reorder or flicker while focus sits on one. Keep focus pinned to a
//     session ID, never an index.
//  3. Borrow tuxmux's entry ergonomics: fuzzy filter on name+cwd, and numeric jump
//     marks (1-9) that bind to the current top rows, so the common case is two
//     keystrokes.
//  4. No modal vim layer. Panes get exactly one prefix key (ctrl+], owned by
//     internal/input) with a visible mode indicator, and nothing more.
//
// Keys live in ONE declarative table, keys.go's `bindings`, which both the key
// handler (mapKey) and the `?` help view (helpRows) read. Do not describe a
// binding anywhere else: a help screen that lies about the keys is worse than no
// help screen. User-facing documentation is docs/HV.md.
package ui

import (
	"context"
	"log/slog"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/actions"
	"github.com/Dukotah/hv/internal/aside"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/usage"
)

// Options wires the console to its collaborators. Everything is an interface so the
// UI is testable with a fake fleet and a recording Runner.
type Options struct {
	Sources     []fleet.Source
	Runner      actions.Runner
	PollSeconds int // default 2

	// Manager is hv's own session manager, when this process has one. With it
	// the Console can render hv-owned panes in place (Phase 2e); without it the
	// Console is exactly the Phase 1 Inbox and every attach is a handoff.
	//
	// It is an interface so the pane view is testable with a fake Manager and
	// pane.Fake backends, which is how every test in this package runs without
	// a TTY, a PTY or a child process.
	Manager session.Manager

	// Client names this client to the Manager. The Manager applies the
	// smallest-attached-viewport rule across attached clients, so the name has
	// to be stable for this console and distinct from other clients'.
	Client string

	// Session, when set, opens straight into the pane view on that session
	// instead of the Inbox. This is `hv attach <id>`.
	Session session.ID

	// Usage returns what a session's chat has used, or nil when that cannot be
	// read. nil shows no usage. It is called from the scan, never while drawing.
	Usage func(s fleet.Session, now time.Time) *usage.Report
	// ProjectRoots is where the project picker (`o`) looks for repositories.
	ProjectRoots []string
	// PaneCommand is what a new hv pane runs; empty keeps the built-in default.
	PaneCommand []string
	// Notice is shown in the status bar at startup: something the user must
	// know that was found out before the Console drew.
	Notice string
	// Lost is the agents that were running when hv last stopped without
	// shutting them down. The Console offers to bring them back.
	Lost []roster.Entry
	// StartOverseer starts an overseer as `hv overseer -d` does, at cols x rows,
	// and returns its session. The overseer panel (` in the Inbox) calls it
	// only when the user presses the key it offers. nil means this Console
	// cannot start one (it has no daemon), and the panel says so.
	StartOverseer func(ctx context.Context, cols, rows int) (session.ID, error)
	// Logger receives what the Console must not print over its own screen (a
	// desktop notification that failed); nil discards it.
	Logger *slog.Logger
}

// Run starts the console and blocks until the user quits.
//
// The program owns the alt screen (set per-frame on tea.View, which is how v2
// does it) and nothing else: Phase 1 emulates no terminal. Attach temporarily
// hands the real terminal to Claude Code via tea.Exec and takes it back after.
func Run(opts Options) error {
	m := newModel(opts)
	m.notifier.live = true // only the real Console notifies; see notify.go
	m.asidePath = aside.Path()
	m.notifier.health = &notify.Health{Path: notify.StatusPath(), Log: opts.Logger, By: "console"}
	_, err := tea.NewProgram(m).Run()
	return err
}
