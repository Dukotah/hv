// Package fleet is hv's domain model: the agent sessions running on this machine,
// and the Sources that discover them.
//
// A Session is deliberately NOT "a pane". hv observes sessions other terminals
// own as well as the panes its own daemon owns, and the latter are just one more
// Source. Nothing in this package may assume hv is the parent.
package fleet

import (
	"context"
	"time"
)

// State is what an agent is doing. The four live values mirror tuios.dev/harness
// (MIT), whose 26 bundled manifests include Claude Code, so a harness-reported
// state can be stored here unchanged.
//
// The distinction that matters: Idle means "finished, nothing to say", while
// NeedsInput means "stopped and waiting on the human". Only the second belongs in
// the Inbox. `claude agents --json` cannot tell them apart; harness can.
type State string

const (
	StateWorking      State = "working"
	StateIdle         State = "idle"
	StateNeedsInput   State = "needs_input"
	StateLimitReached State = "limit_reached"
	StateDone         State = "done"
	StateUnknown      State = "unknown"
)

// Kind is how the session is hosted, which decides what we may do to it.
type Kind string

const (
	// KindBackground is daemon-hosted (`claude --bg`): attachable, log-readable,
	// stoppable. It has a control socket under /tmp/cc-daemon-<uid>/<id>/.
	KindBackground Kind = "background"
	// KindInteractive is owned by somebody else's terminal window. Observable only:
	// `claude attach` and `claude logs` both reject it. Jumping to one requires a
	// multiplexer that already owns its terminal — see TmuxTarget, and Phase 2.
	KindInteractive Kind = "interactive"
)

// Session is one agent, from any Source.
type Session struct {
	// ID is stable across scans and is what every Action takes. For a background
	// session it is Claude Code's short id; otherwise "pid:<n>", which
	// QualifyPIDs turns into "pid:<n>@<start>" once the process's start time is
	// known, so a recycled pid can never inherit the identity. Stability is a
	// hard requirement: a planned ack/snooze lifecycle hangs off it (see
	// docs/ROADMAP.md).
	ID        string
	SessionID string // Claude Code's conversation UUID, when known
	Name      string
	CWD       string
	Kind      Kind
	PID       int

	State State
	// StateReason is why, in the Source's own words — harness returns which rule
	// fired and which strings were missing. Never drop it: an Inbox that cannot
	// explain itself gets ignored, and a wrong state must be traceable to one rule.
	StateReason string

	Harness   string // "claude-code", "codex", ... ; "" if unidentified
	StartedAt time.Time
	// LastChange is when the session entered its current State: the hook's
	// own time when a hook reported it, otherwise stamped by the scan loop
	// (rank.Tracker) when it sees a transition. Zero means unknown.
	LastChange time.Time
	// ChangeAtLeast says LastChange is only a lower bound: the session was
	// already in its state when it was first seen, so the state began then or
	// earlier. A display must not present it as the moment the state began.
	ChangeAtLeast bool
	// ScreenAt is when a screen rule read State off the agent's own pane; zero
	// for a state from anywhere else, or when no rule matched. PermissionPrompt
	// marks a needs_input that a permission dialog on that screen caused. Merge
	// uses the two to tell an answered dialog from an open one (see Released).
	ScreenAt         time.Time `json:"-"`
	PermissionPrompt bool      `json:"-"`
	// CompletedPromptAt belongs to the winning hook state, not the scan clock.
	CompletedPromptAt time.Time `json:"-"`
	// ProcStart is the OS start time of the process PID names, from a source
	// that read the process table. It is identity, not age: it is what tells
	// a live pid apart from the same number reused by a later process.
	ProcStart time.Time

	// Attachable reports whether Actions.Attach can succeed. Background only, today.
	Attachable bool
	// TmuxTarget is "session:window.pane" when this PID was found inside a tmux
	// pane, else "". A non-empty value makes an interactive session jumpable.
	TmuxTarget string
}

// InInbox reports whether this session is waiting on the human.
func (s Session) InInbox() bool {
	return s.State == StateNeedsInput || s.State == StateLimitReached
}

// Source discovers sessions. Implementations must be read-only, must not block
// longer than the context allows, and must return a partial result with an error
// rather than nothing — one broken source may never blank the fleet view.
type Source interface {
	Name() string
	Scan(ctx context.Context) ([]Session, error)
}

// Merge folds multiple sources' results into one fleet, later sources enriching
// earlier ones by ID rather than replacing them (so a proc/harness scan can add
// real State to a session the Claude Code daemon only reported as busy/idle).
// Implemented in merge.go.
type Merger interface {
	Merge(prior, next []Session) []Session
}
