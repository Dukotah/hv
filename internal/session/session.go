// Package session is hv's integration layer: the thing that actually owns panes and
// arranges them. It is what turns internal/pane, internal/layout and
// internal/input from libraries into a multiplexer.
//
// Everything above it is a client. The daemon's handlers call a Manager; the Console
// renders from one. Neither owns a pane, and neither may reach into pane or layout
// directly for state a Manager can answer — otherwise there are two sources of truth
// about which panes exist, and they will disagree.
//
// # Two decisions worth stating once
//
// A pane IS a layout leaf. PaneID is layout.ID, not a separate identifier mapped onto
// one. A mapping table between "panes" and "leaves" is a second source of truth and a
// standing invitation to leak one when the other is removed.
//
// A pane outlives its clients. Detaching, dropping a connection, or shutting the
// server down must never kill a pane — surviving a disconnect is the entire reason a
// multiplexer exists rather than a terminal. Only Kill and ClosePane end one.
package session

import (
	"context"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
)

// ID names a session. Stable for the session's life and unique within a Manager.
type ID string

// PaneID names a pane. It is deliberately the same type layout uses for a leaf.
type PaneID = layout.ID

// CreateSpec describes a session to create.
type CreateSpec struct {
	Name string
	// Cols/Rows are the initial viewport. Zero means a documented default rather
	// than a zero-sized session.
	Cols, Rows  int
	Constraints layout.Constraints
	// First, when non-nil, is a pane to open immediately, so "create a session" and
	// "start an agent in it" are one round trip instead of two.
	First *PaneSpec
	// Origin says what started the session when it was not a person typing:
	// `hv up` sets "up:<file>" so `hv down` can stop exactly what that file
	// started and nothing else. Empty for a session a person started. It is
	// a label the Manager keeps and reports, never a reason to act.
	Origin string
}

// PaneSpec describes a pane to start.
type PaneSpec struct {
	Command []string
	Dir     string
	Env     []string
	// Split places the new pane in Target's workspace, even if it is hidden.
	// A zero Target uses the active workspace's focused tile.
	Target          PaneID
	Split           layout.Orient
	ScrollbackLines int
}

// PaneInfo is one pane's state, as a client sees it.
type PaneInfo struct {
	ID         PaneID
	Workspace  string // Owning workspace, empty from older managers.
	Geometry   layout.Info
	Cols, Rows int
	Title      string
	Pid        int
	Exited     bool
	ExitErr    string
	// ExitCode is the child's status once Exited, or -1 when it is unknown or
	// the pane was signalled. Not folded into ExitErr: a caller deciding
	// "did my agent finish or crash?" must not have to parse a human sentence,
	// and 0 is reserved for a real, observed success.
	ExitCode int
	// ExitedAt is when the process was seen to end; zero while it runs, and
	// for a pane inherited dead across `hv upgrade`.
	ExitedAt time.Time
	Command  []string
	// Dir is the directory the pane's command was started in.
	Dir string
	// HeldState and HeldSince are the agent state hv's daemon last read for
	// this pane and when the pane entered it, as the daemon has seen it. Only
	// a daemon-backed Manager knows them; zero means not known.
	HeldState fleet.State
	HeldSince time.Time
}

// WorkspaceInfo describes one workspace in a session, in workspace order.
type WorkspaceInfo struct {
	Name  string
	Panes int
}

// Info is one session's state.
type Info struct {
	ID        ID
	Name      string
	Workspace string
	// Workspaces lists every workspace in the session, in order, with its pane
	// count. Active is the one named by Workspace. Empty from an older daemon
	// or a Manager that predates workspaces.
	Workspaces []WorkspaceInfo
	// Panes includes every workspace in workspace order, then pane order.
	// Focused, Zoomed and Layout describe only the active workspace.
	Panes    []PaneInfo
	Focused  PaneID
	Zoomed   PaneID // Explicitly zoomed pane in the active workspace, or empty.
	Attached int
	Created  time.Time
	// Origin is [CreateSpec].Origin, as the session was created with it.
	Origin string
	// Layout is the active workspace's tree as [layout.Tree.EncodeTree] wrote
	// it: splits, orientations and ratios, which Panes (leaves only) cannot
	// carry. A renderer decodes it with [layout.DecodeTree] and asks it for
	// rectangles, so the arithmetic stays layout's. Nil when the Manager does
	// not know it, as with a daemon older than this field.
	Layout []byte
}

// EventKind is what happened.
type EventKind string

const (
	// EventPaneOutput carries bytes a pane produced. Data is only valid until the
	// receiver returns from handling it: the Manager may reuse the buffer.
	EventPaneOutput EventKind = "pane.output"
	EventPaneExit   EventKind = "pane.exit"
	// EventLayout means geometry changed and a client must repaint from Info.
	EventLayout        EventKind = "layout"
	EventSessionClosed EventKind = "session.closed"
)

// Event is one notification to a subscriber.
type Event struct {
	Kind    EventKind
	Session ID
	Pane    PaneID
	Data    []byte
	ExitErr string
	// ExitCode accompanies EventPaneExit: the child's status, or -1 when it is
	// unknown or the pane was signalled. Zero on every other event kind, which
	// is why a consumer must switch on Kind before reading it.
	ExitCode int
}

// Manager owns sessions. Implementations must be safe for concurrent use: the daemon
// calls one from many connection goroutines at once.
type Manager interface {
	Create(ctx context.Context, spec CreateSpec) (Info, error)
	List(ctx context.Context) ([]Info, error)
	Get(ctx context.Context, id ID) (Info, error)
	Kill(ctx context.Context, id ID) error

	NewPane(ctx context.Context, id ID, spec PaneSpec) (PaneInfo, error)
	ClosePane(ctx context.Context, id ID, p PaneID) error

	// Write sends raw bytes to a pane. Callers that mean a keystroke, a mouse report
	// or a paste must go through internal/input and the backend instead, so the
	// bracketed-paste sanitiser is never bypassed. See internal/pane: a payload
	// pre-wrapped in ESC[200~/ESC[201~ handed to Write re-opens a prompt injection.
	Write(ctx context.Context, id ID, p PaneID, b []byte) error

	// Resize sets a CLIENT's viewport. Several clients may be attached at different
	// sizes, so the session's effective size is the SMALLEST attached viewport —
	// anything larger would draw off the edge of the smaller client. An
	// implementation must document and test this, including the case where the
	// smallest client detaches and the session grows back.
	Resize(ctx context.Context, id ID, client string, cols, rows int) error

	// Split/Zoom/Focus mutate the layout. They must leave the geometry exactly
	// tiling, which internal/layout already guarantees — do not recompute
	// geometry here.
	Focus(ctx context.Context, id ID, p PaneID) error
	Zoom(ctx context.Context, id ID, p PaneID, zoom bool) error

	// Snapshot serialises a pane for reattach, via pane.EncodeSnapshot.
	Snapshot(ctx context.Context, id ID, p PaneID, scrollbackLines int) ([]byte, error)

	// Backend exposes a pane's backend for an IN-PROCESS renderer, so the Console
	// can paint from the grid without round-tripping every cell through the
	// protocol. Remote clients use Snapshot and EventPaneOutput instead.
	Backend(id ID, p PaneID) (pane.PaneBackend, bool)

	// Subscribe returns a session's event stream and a cancel function that must be
	// safe to call twice.
	//
	// THE RULE THIS INTERFACE EXISTS TO ENFORCE: a slow or dead subscriber must
	// never block a pane's output pump. If a subscriber cannot keep up, drop its
	// events (and tell it, so it can repaint from Snapshot) — never apply
	// backpressure to the PTY. One wedged client must not freeze the agent, and an
	// unbuffered fan-out is how every naive multiplexer deadlocks.
	Subscribe(ctx context.Context, id ID) (<-chan Event, func(), error)

	// Close shuts the Manager down. Per the package contract it does NOT kill panes
	// unless the implementation documents that it does.
	Close() error
}
