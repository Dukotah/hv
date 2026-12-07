// Package actions is everything hv does TO a session. It is the only package that
// shells out, so it is the only one that needs mocking elsewhere.
package actions

import (
	"context"

	"github.com/Dukotah/hv/internal/hv/fleet"
)

// Runner performs the side effects. Every method must validate against the
// session's Kind first and return ErrNotAttachable (etc.) rather than shelling out
// and letting Claude Code's "No job matching" reach the user as a mystery.
type Runner interface {
	// Attach hands this terminal to the session and blocks until it exits. It is a
	// HANDOFF, not an embed: the UI must suspend before calling it and redraw after.
	// This is what lets Phase 1 ship with no terminal emulation at all.
	// Background sessions only.
	Attach(ctx context.Context, s fleet.Session) error

	// New starts a background session and returns its short id. An empty prompt is
	// valid and means "start it waiting for input".
	New(ctx context.Context, cwd, prompt string) (id string, err error)

	// Stop stops a running session; its conversation survives for resume.
	Stop(ctx context.Context, s fleet.Session) error

	// Respawn restarts a background session on the current Claude Code version.
	Respawn(ctx context.Context, s fleet.Session) error

	// Logs returns the last n lines of a background session's output, ANSI stripped,
	// for the preview pane. Must never block the UI: honour the context.
	Logs(ctx context.Context, s fleet.Session, lines int) (string, error)

	// Jump focuses an interactive session's tmux pane. Requires s.TmuxTarget != "".
	Jump(ctx context.Context, s fleet.Session) error
}
