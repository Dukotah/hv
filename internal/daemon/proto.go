// Package daemon is hv's control plane: a long-lived process that owns sessions
// and panes, and a client that talks to it over a local socket.
//
// The point of the split is that a pane outlives every terminal attached to it.
// A client crash, a closed laptop lid or an SSH drop must not touch the PTY, so
// nothing about a pane may live in the client. The protocol here is the only way
// a client reaches one.
//
// Phase 2a (this lane) ships the transport, the frame codec, the typed verb set
// and the server lifecycle. It deliberately ships NO pane implementation and NO
// layout: the handlers for the pane and session verbs are registered by later
// lanes (and wired in cmd/hv) against the request/response types defined here.
// A verb with no handler returns [CodeUnimplemented], which is what a client
// sees today.
package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
)

// ProtoVersion is the wire protocol version this build speaks.
//
// The rule is strict equality, checked at handshake: a client of a different
// version is refused with [CodeProtoMismatch] and a readable message. There is
// no negotiation and no "compatible range", because the failure mode we are
// avoiding is a silently mis-parsed pane write, and a daemon is replaced by
// restarting it, not by supporting five years of clients.
//
// Note this is independent of [pane.SnapshotVersion]: snapshots cross hv
// upgrades (an old snapshot restored by a new daemon) and so are deliberately
// forgiving, while live frames do not and are not.
const ProtoVersion = 1

// FrameType discriminates the three things that cross the wire. One flat
// envelope carries all three so that the codec is a single
// json.Marshal/Unmarshal per line, with no polymorphic decoding.
type FrameType string

// Frame types.
const (
	// FrameRequest is client -> server.
	FrameRequest FrameType = "req"
	// FrameResponse is server -> client, answering exactly one request ID.
	FrameResponse FrameType = "res"
	// FrameEvent is server -> client, unsolicited. Events have no ID and are
	// never acknowledged; a client that misses one must reconcile with a list or
	// a snapshot fetch, never assume the stream is complete.
	FrameEvent FrameType = "evt"
)

// Verb names a request.
type Verb string

// The verb set. This is the contract 2b/2c/2d code against.
const (
	// VerbHello is the handshake and MUST be the first request on a connection.
	VerbHello Verb = "hello"
	// VerbPing is a liveness probe. It is also how the stale-socket takeover
	// path decides whether an existing socket has an owner.
	VerbPing Verb = "ping"

	// VerbSessionCreate starts a session (a named set of panes).
	VerbSessionCreate Verb = "session.create"
	// VerbSessionList lists sessions and their panes.
	VerbSessionList Verb = "session.list"
	// VerbSessionKill ends a session and every pane in it.
	VerbSessionKill Verb = "session.kill"
	// VerbSessionWorkspace manages named workspaces within a session. Only a
	// daemon that advertises [FeatureWorkspaces] knows it.
	VerbSessionWorkspace Verb = "session.workspace"

	// VerbPaneCreate starts a pane, optionally by splitting an existing one.
	VerbPaneCreate Verb = "pane.create"
	// VerbPaneWrite writes bytes to a pane's PTY.
	VerbPaneWrite Verb = "pane.write"
	// VerbPaneInput delivers one key press or mouse event to a pane.
	//
	// It is not pane.write, on purpose. A key has to be ENCODED, and the right
	// encoding depends on modes the program in the pane set (kitty keyboard,
	// application cursor keys, which mouse protocol): only the daemon's own
	// backend knows those for certain. So a client sends the event and the
	// daemon's backend encodes it, exactly as it would for a local Console.
	VerbPaneInput Verb = "pane.input"
	// VerbPaneResize resizes a pane's grid.
	VerbPaneResize Verb = "pane.resize"
	// VerbPaneClose closes one pane.
	VerbPaneClose Verb = "pane.close"
	// VerbPaneFocus moves a session's keyboard focus to one pane.
	//
	// It is a verb of its own rather than a flag on another because focus is
	// session state a remote client must be able to change: without it a
	// second terminal can see a session's panes and cannot choose which one it
	// types into, and [session.Manager] names Focus as part of the contract
	// every client codes against.
	VerbPaneFocus Verb = "pane.focus"
	// VerbPaneZoom zooms one pane to fill its workspace, or unzooms.
	VerbPaneZoom Verb = "pane.zoom"
	// VerbSplitRatio moves a divider: it sets one split's share of its
	// container. Only a daemon that advertises [FeatureSplitRatio] knows it.
	VerbSplitRatio Verb = "split.ratio"

	// VerbAttach subscribes this connection to a session's events.
	VerbAttach Verb = "attach"
	// VerbDetach unsubscribes. Dropping the connection is equivalent.
	VerbDetach Verb = "detach"

	// VerbSnapshotFetch returns an encoded pane snapshot for repaint.
	VerbSnapshotFetch Verb = "snapshot.fetch"

	// VerbShutdown asks the daemon to stop gracefully.
	VerbShutdown Verb = "shutdown"

	// VerbDaemonUpgrade asks the daemon to replace its own process image while
	// KEEPING the panes running in it. It is deliberately a separate verb from
	// VerbShutdown and not a flag on it, because the two promise opposite
	// things about the user's agents: shutdown ends them, upgrade carries them.
	// A client that confused the two would kill a fleet.
	VerbDaemonUpgrade Verb = "daemon.upgrade"

	// VerbRecordStart starts recording a pane to an asciicast file, in the
	// daemon, so it goes on with no client attached ([FeatureRecord]).
	VerbRecordStart Verb = "record.start"
	// VerbRecordStop ends a pane's recording.
	VerbRecordStop Verb = "record.stop"
	// VerbRecordList lists the recordings in progress.
	VerbRecordList Verb = "record.list"
)

// EventKind names a server-pushed event.
type EventKind string

// Event kinds.
const (
	// EventPaneOutput says a pane's grid changed. It carries damage, not bytes:
	// the client repaints from its own backend copy or re-fetches a snapshot.
	EventPaneOutput EventKind = "pane.output"
	// EventPaneExit says a pane's process ended.
	EventPaneExit EventKind = "pane.exit"
	// EventPaneState says a pane's agent state changed (the Inbox signal).
	EventPaneState EventKind = "pane.state"
	// EventSessionClosed says a session is gone.
	EventSessionClosed EventKind = "session.closed"
	// EventShuttingDown says the daemon is going away. A client that sees it
	// should stop retrying.
	EventShuttingDown EventKind = "daemon.shutdown"
	// EventLayout says a session's geometry changed and a client must repaint
	// from the session's state. It deliberately carries no geometry: it is
	// emitted on the Manager's event path, where calling back into the Manager
	// to fetch the new layout would invert a lock order.
	EventLayout EventKind = "layout"
	// EventResync says the daemon DROPPED events for this client, which must
	// now repaint from snapshot.fetch rather than assume its stream is intact.
	//
	// It is the honest half of the no-backpressure rule: a slow client's events
	// are discarded instead of stalling a pane's output pump, and this is how
	// it is told so. A client that ignores it paints a hole forever.
	EventResync EventKind = "resync"
)

// Error codes. These are stable strings, not numbers, because they appear in
// log lines a human reads.
const (
	CodeProtoMismatch = "proto_mismatch"
	CodeBadRequest    = "bad_request"
	CodeNoHandshake   = "no_handshake"
	CodeUnknownVerb   = "unknown_verb"
	CodeUnimplemented = "unimplemented"
	CodeNotFound      = "not_found"
	CodeInternal      = "internal"
	CodeShuttingDown  = "shutting_down"
	CodeFrameTooLarge = "frame_too_large"
	CodeUnsupportedOS = "unsupported_platform"

	// CodePaneWriteTimeout does not imply the input was discarded.
	CodePaneWriteTimeout = "pane_write_timeout"

	// session.workspace failures. A workspace name can itself contain words
	// from an error message, so clients identify the failure by code.
	CodeNoWorkspace       = "workspace_not_found"
	CodeWorkspaceNotEmpty = "workspace_not_empty"
	CodeLastWorkspace     = "last_workspace"
	CodeWorkspaceExists   = "workspace_exists"
	CodeWorkspaceName     = "invalid_workspace_name"
)

// Error is a protocol-level failure. It is the body of a non-OK response.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Frame is the wire envelope. One JSON object per line.
type Frame struct {
	Proto   int             `json:"proto"`
	Type    FrameType       `json:"type"`
	ID      string          `json:"id,omitempty"`
	Verb    Verb            `json:"verb,omitempty"`
	Event   EventKind       `json:"event,omitempty"`
	OK      bool            `json:"ok,omitempty"`
	Error   *Error          `json:"error,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ---------------------------------------------------------------------------
// Payloads. Every verb has a named request and response struct; nothing here is
// a map[string]any, so a lane that mis-names a field fails to compile instead of
// failing at runtime in front of a user.
// ---------------------------------------------------------------------------

// HelloRequest opens a connection.
type HelloRequest struct {
	Proto         int    `json:"proto"`
	ClientName    string `json:"clientName,omitempty"`
	ClientVersion string `json:"clientVersion,omitempty"`
	// Notifies says this client tells the user when an agent starts waiting
	// (the Console does, while it is open, because it knows which agent is
	// in front of the user). A daemon that notifies on its own stays quiet
	// while such a client is connected, so nothing is said twice. Additive:
	// an older client omits it and the daemon notifies; an older daemon
	// ignores it and only the Console notifies, as before.
	Notifies bool `json:"notifies,omitempty"`
}

// HelloResponse answers the handshake.
type HelloResponse struct {
	Proto           int       `json:"proto"`
	ServerVersion   string    `json:"serverVersion,omitempty"`
	PID             int       `json:"pid,omitempty"`
	StartedAt       time.Time `json:"startedAt,omitzero"`
	SnapshotVersion int       `json:"snapshotVersion,omitempty"`
	// Features names what this daemon can do beyond the first protocol. A
	// daemon outlives the hv binary that started it — that is its job — so a
	// freshly installed hv routinely talks to a daemon from the build before.
	// Features is how the client finds that out and says so, instead of
	// sending a verb the old daemon has never heard of.
	Features []string `json:"features,omitempty"`
}

// FeaturePaneInput is typed key and mouse input for a pane ([VerbPaneInput]).
// A daemon without it cannot be typed into from a remote client.
const FeaturePaneInput = "pane.input"

// FeatureSplitRatio is moving a divider ([VerbSplitRatio]). A daemon without it
// can show a split but not resize one.
const FeatureSplitRatio = "split.ratio"

// FeatureRecord is recording panes ([VerbRecordStart], [VerbRecordStop],
// [VerbRecordList]). A daemon without it predates `hv record`.
const FeatureRecord = "record"

// FeatureWorkspaces is named workspaces per session ([VerbSessionWorkspace]).
// A daemon without it has one workspace per session and rejects workspace
// commands.
const FeatureWorkspaces = "workspaces"

// Has reports whether the daemon advertised a feature.
func (h HelloResponse) Has(feature string) bool {
	for _, f := range h.Features {
		if f == feature {
			return true
		}
	}
	return false
}

// PingRequest is empty.
type PingRequest struct{}

// PingResponse carries the server's clock, which is how a client distinguishes
// "the daemon answered" from "something else is listening on this path".
type PingResponse struct {
	ServerTime time.Time `json:"serverTime,omitzero"`
	Sessions   int       `json:"sessions,omitempty"`
}

// PaneInfo describes one pane. State and StateReason are [fleet]'s, not a second
// vocabulary: the roadmap makes the daemon's own panes one more fleet.Source, so
// a pane's state must be storable in a fleet.Session unchanged.
type PaneInfo struct {
	Workspace   string      `json:"workspace,omitempty"`
	ID          string      `json:"id"`
	SessionID   string      `json:"sessionId"`
	Title       string      `json:"title,omitempty"`
	CWD         string      `json:"cwd,omitempty"`
	PID         int         `json:"pid,omitempty"`
	Cols        int         `json:"cols,omitempty"`
	Rows        int         `json:"rows,omitempty"`
	State       fleet.State `json:"state,omitempty"`
	StateReason string      `json:"stateReason,omitempty"`
	Harness     string      `json:"harness,omitempty"`
	CreatedAt   time.Time   `json:"createdAt,omitzero"`
	Exited      bool        `json:"exited,omitempty"`
	// ExitCode is the pane's status once Exited, -1 when unknown or signalled.
	// NOT omitempty: 0 is a real, meaningful status (a clean exit), and
	// omitting it would make a successful exit indistinguishable from a field
	// the sender never set.
	ExitCode int `json:"exitCode"`
	// ExitErr is why the process ended, when it ended badly. It is a string
	// because an exit reason crosses the wire as something a human reads, not
	// as an errno a client switches on.
	ExitErr string `json:"exitErr,omitempty"`
	// ExitedAt is when the daemon saw the process end; zero while it runs.
	// Additive: a daemon that predates it sends nothing, which reads as
	// "not known", never as a time.
	ExitedAt time.Time `json:"exitedAt,omitzero"`
	// Command is what the pane runs, for a client that lists panes.
	Command []string `json:"command,omitempty"`
	// HeldState and HeldSince are the agent state the daemon's own watcher
	// last read for this pane and when, as far as the daemon has seen, the
	// pane entered it (see [Server.RecordPaneStates]). The daemon outlives
	// every Console, so this is what lets a new Console say "waiting 10m"
	// instead of starting the clock at zero. Set only for a pane the watcher
	// read recently (today: an agent session's first pane); absent otherwise.
	// Additive: an older daemon sends neither, which reads as "not known",
	// and an older client ignores both.
	HeldState fleet.State `json:"heldState,omitempty"`
	HeldSince time.Time   `json:"heldSince,omitzero"`
}

// SessionLayout is what [SessionInfo].Layout carries: the layout nodes behind a
// session's panes, as the session layer reports them.
//
// SessionInfo.Layout stays json.RawMessage on the wire, so the session layer
// can change what it puts there without a protocol change. This struct is the
// shape the daemon writes today, exported so a client can decode it.
type SessionLayout struct {
	Nodes []layout.Info `json:"nodes,omitempty"`
	// Tree is the active workspace's whole tree, as layout.Tree.EncodeTree
	// writes it. Nodes lists leaves only, so a client could not place panes
	// from it; Tree carries the splits and ratios too. Optional and additive:
	// an older daemon omits it and its clients fall back to a provisional
	// tiling, and an older client ignores it.
	Tree json.RawMessage `json:"tree,omitempty"`
}

// WorkspaceInfo is one named workspace in a session, in workspace order.
type WorkspaceInfo struct {
	Name  string `json:"name"`
	Panes int    `json:"panes"`
}

// SessionInfo describes one session.
type SessionInfo struct {
	ID        string     `json:"id"`
	Name      string     `json:"name,omitempty"`
	CWD       string     `json:"cwd,omitempty"`
	CreatedAt time.Time  `json:"createdAt,omitzero"`
	Panes     []PaneInfo `json:"panes,omitempty"`
	// Attached is how many clients are currently attached. Zero is normal and
	// must never affect a pane's life.
	Attached int `json:"attached,omitempty"`
	// Workspace names the active workspace. Panes lists all workspaces.
	Workspace string `json:"workspace,omitempty"`
	// Workspaces lists every workspace in the session, in order, with its pane
	// count. Additive: older daemons omit it and older clients ignore it.
	Workspaces []WorkspaceInfo `json:"workspaces,omitempty"`
	// Focused is the pane keystrokes go to.
	Focused string `json:"focused,omitempty"`
	// Zoomed identifies a pane explicitly zoomed in the active workspace.
	// Empty means unzoomed. Older daemons omit the field entirely.
	Zoomed *string `json:"zoomed,omitempty"`
	// Layout is an opaque, 2c-owned serialised layout tree. This lane
	// deliberately does not specify its contents: it is carried as raw JSON so
	// 2c can define it without a protocol change.
	Layout json.RawMessage `json:"layout,omitempty"`
	// Origin is what started the session when it was not a person: "up:<file>"
	// for `hv up`. Empty for a person's session, and from a daemon older than
	// the field, which does not keep it.
	Origin string `json:"origin,omitempty"`
}

// SessionCreateRequest starts a session with one initial pane.
type SessionCreateRequest struct {
	Name string `json:"name,omitempty"`
	// Origin labels the session with what started it (see SessionInfo). An
	// older daemon ignores it.
	Origin  string   `json:"origin,omitempty"`
	CWD     string   `json:"cwd,omitempty"`
	Command []string `json:"command,omitempty"`
	Env     []string `json:"env,omitempty"`
	Cols    int      `json:"cols,omitempty"`
	Rows    int      `json:"rows,omitempty"`
}

// SessionCreateResponse returns the new session.
type SessionCreateResponse struct {
	Session SessionInfo `json:"session"`
}

// SessionListRequest is empty.
type SessionListRequest struct{}

// SessionListResponse lists every live session.
type SessionListResponse struct {
	Sessions []SessionInfo `json:"sessions,omitempty"`
}

// SessionKillRequest ends a session.
type SessionKillRequest struct {
	ID string `json:"id"`
	// Force skips the polite signal. A pane's agent is a node process tree, so
	// an implementation MUST go through internal/platform.KillProcessTree either
	// way — killing the direct child orphans the rest.
	Force bool `json:"force,omitempty"`
}

// SessionKillResponse confirms.
type SessionKillResponse struct {
	ID     string `json:"id"`
	Killed bool   `json:"killed"`
}

// SplitDirection is how a new pane divides an existing one.
//
// The geometry this implies is 2c's to define; this lane only fixes the two
// names so the protocol does not change when 2c lands.
type SplitDirection string

// Split directions.
const (
	SplitNone       SplitDirection = ""
	SplitHorizontal SplitDirection = "h"
	SplitVertical   SplitDirection = "v"
)

// PaneCreateRequest starts a pane.
type PaneCreateRequest struct {
	SessionID string   `json:"sessionId"`
	Command   []string `json:"command,omitempty"`
	CWD       string   `json:"cwd,omitempty"`
	Env       []string `json:"env,omitempty"`
	Cols      int      `json:"cols,omitempty"`
	Rows      int      `json:"rows,omitempty"`
	// SplitFrom is the pane to divide; empty means "wherever the layout puts a
	// first pane".
	SplitFrom string         `json:"splitFrom,omitempty"`
	Direction SplitDirection `json:"direction,omitempty"`
}

// PaneCreateResponse returns the new pane.
type PaneCreateResponse struct {
	Pane PaneInfo `json:"pane"`
}

// PaneWriteRequest writes to a pane's PTY.
//
// Data is raw bytes (base64 on the wire, by encoding/json's []byte rule) and is
// written verbatim. Bracketed says the data is a paste and must be wrapped in
// DECSET 2004 markers *by the backend* when the program enabled them — the
// client MUST NOT add the markers itself, because only the pane knows whether
// the program wants them. This field is the protocol half of the ADR-001 paste
// gate.
type PaneWriteRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId"`
	Data      []byte `json:"data,omitempty"`
	Bracketed bool   `json:"bracketed,omitempty"`
}

// PaneWriteResponse reports how many bytes were accepted. A short write is an
// error, not a partial success.
type PaneWriteResponse struct {
	N int `json:"n"`
}

// PaneInputRequest delivers one input event to a pane. Exactly one of Key and
// Mouse is set; a request with neither, or both, is refused rather than guessed
// at. Pasted text does NOT travel here: it goes through pane.write with
// Bracketed set, which is the one path the paste sanitiser lives on.
type PaneInputRequest struct {
	SessionID string           `json:"sessionId"`
	PaneID    string           `json:"paneId"`
	Key       *pane.KeyEvent   `json:"key,omitempty"`
	Mouse     *pane.MouseEvent `json:"mouse,omitempty"`
}

// PaneInputResponse acknowledges that the event was handed to the backend.
type PaneInputResponse struct{}

// PaneResizeRequest resizes a pane.
type PaneResizeRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

// PaneResizeResponse returns the size actually applied, which may differ from
// the request if the layout constrains it.
type PaneResizeResponse struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// PaneCloseRequest closes one pane.
type PaneCloseRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId"`
	Force     bool   `json:"force,omitempty"`
}

// PaneCloseResponse confirms.
type PaneCloseResponse struct {
	Closed bool `json:"closed"`
}

// PaneFocusRequest moves focus. There is no "unfocus": a session always has a
// focused pane, so focus moves rather than toggles.
type PaneFocusRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId"`
}

// PaneFocusResponse echoes the pane that now has focus, which a client uses
// instead of assuming its request won: another client may focus a different
// pane a millisecond later, and the echo is the daemon's answer, not a guess.
type PaneFocusResponse struct {
	Focused string `json:"focused,omitempty"`
}

// PaneZoomRequest zooms a pane, or unzooms the workspace when Zoom is false.
type PaneZoomRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId"`
	Zoom      bool   `json:"zoom,omitempty"`
}

// SplitRatioRequest sets a split's ratio in the session's active workspace.
// SplitID is a split node's id from the tree in [SessionLayout].Tree; Ratio is
// the first child's share, strictly between 0 and 1.
type SplitRatioRequest struct {
	SessionID string  `json:"sessionId"`
	SplitID   string  `json:"splitId"`
	Ratio     float64 `json:"ratio"`
}

// SplitRatioResponse confirms. Like [PaneZoomResponse] it carries no geometry:
// the change arrives as [EventLayout] and the client re-reads the session.
type SplitRatioResponse struct{}

// WorkspaceOp selects one operation for [VerbSessionWorkspace].
type WorkspaceOp string

const (
	WorkspaceCreate WorkspaceOp = "create"
	WorkspaceRename WorkspaceOp = "rename"
	WorkspaceSwitch WorkspaceOp = "switch"
	WorkspaceClose  WorkspaceOp = "close"
	WorkspaceMove   WorkspaceOp = "move"
)

// SessionWorkspaceRequest manages named workspaces in one session. Only a
// daemon that advertises [FeatureWorkspaces] accepts it.
//
//   - create: Name is the new workspace name (empty auto-names).
//   - rename: Name is the workspace to rename (empty means active); Target is the new name.
//   - switch: Name is the workspace to activate.
//   - close:  Name is the empty workspace to remove (empty means active).
//   - move:   PaneID (empty means active focused pane) moves to Target workspace.
type SessionWorkspaceRequest struct {
	SessionID string      `json:"sessionId"`
	Op        WorkspaceOp `json:"op"`
	Name      string      `json:"name,omitempty"`
	Target    string      `json:"target,omitempty"`
	PaneID    string      `json:"paneId,omitempty"`
}

// SessionWorkspaceResponse answers [VerbSessionWorkspace] with the updated
// session state.
type SessionWorkspaceResponse struct {
	Session SessionInfo `json:"session"`
}

// PaneZoomResponse confirms. Geometry is deliberately not returned: the layout
// change arrives as [EventLayout] and the client re-reads the session, which is
// the one path that cannot drift from the daemon's tree.
type PaneZoomResponse struct {
	Zoomed bool `json:"zoomed"`
}

// AttachRequest subscribes the connection to a session.
//
// Attach is a subscription, not ownership: several clients may attach to one
// session, each gets the same event sequence, and detaching never touches a PTY.
type AttachRequest struct {
	SessionID string `json:"sessionId"`
	// Cols and Rows are this client's viewport. A session's pane size is the
	// minimum over attached clients, as tmux does; zero means "do not constrain".
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
}

// AttachResponse returns the attachment and the session as it stands, so a
// client can paint before the first event arrives.
type AttachResponse struct {
	AttachID string      `json:"attachId"`
	Session  SessionInfo `json:"session"`
}

// DetachRequest ends an attachment.
type DetachRequest struct {
	AttachID string `json:"attachId"`
}

// DetachResponse confirms.
type DetachResponse struct {
	Detached bool `json:"detached"`
}

// SnapshotFetchRequest asks for a pane's repaint state.
type SnapshotFetchRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId"`
	// ScrollbackLines caps how many trailing scrollback lines to include. Zero
	// means the daemon's default; negative means none.
	ScrollbackLines int `json:"scrollbackLines,omitempty"`
}

// SnapshotFetchResponse carries an encoded snapshot.
//
// Encoded is the output of pane.EncodeSnapshot: self-describing, versioned, and
// NOT this protocol's business to interpret. A client that cannot decode it
// (older build, newer snapshot) repaints from the next output event instead of
// failing — see pane.ErrSnapshotVersion.
type SnapshotFetchResponse struct {
	PaneID  string `json:"paneId"`
	Encoded []byte `json:"encoded,omitempty"`
	// Version echoes the snapshot format version, so a client can log a
	// mismatch without decoding.
	Version int `json:"version,omitempty"`
}

// ShutdownRequest asks the daemon to stop.
type ShutdownRequest struct {
	// Force stops even with sessions still alive. Without it, a daemon with live
	// sessions refuses, because a stray shutdown must not kill the user's agents.
	Force bool `json:"force,omitempty"`
}

// ShutdownResponse confirms the daemon accepted the request. The daemon answers
// before it closes the listener, so this response is deliverable.
type ShutdownResponse struct {
	Accepted bool `json:"accepted"`
}

// DaemonUpgradeRequest asks the daemon to re-exec itself in place.
type DaemonUpgradeRequest struct {
	// Reason is free text recorded in the daemon's log, so an upgrade that
	// turns out to have lost something can be traced to whoever asked for it.
	// It is never interpreted.
	Reason string `json:"reason,omitempty"`
}

// DaemonUpgradeResponse confirms the daemon accepted the request.
//
// Accepted means the daemon will now try, not that it worked: the exec destroys
// this connection, so there is no frame in which a success could be reported.
// A client confirms the outcome by reconnecting and comparing PID and Started —
// the pid is unchanged by an in-place upgrade, and that is precisely the proof
// that the panes were carried rather than restarted.
type DaemonUpgradeResponse struct {
	Accepted bool `json:"accepted"`
	// PID is the daemon's process id, which an in-place upgrade does not change.
	PID int `json:"pid"`
	// Sessions is how many sessions are being carried.
	Sessions int `json:"sessions"`
	// NewProcess is true when the upgrade hands the panes to a NEW daemon
	// process rather than exec'ing in place (Windows, which has no exec). The
	// pid then CHANGES, and a client must judge success by a new pid that
	// serves the same sessions instead of by an unchanged one. Absent from
	// older daemons, which only ever upgraded in place.
	NewProcess bool `json:"newProcess,omitempty"`
}

// RecordStartRequest starts recording one pane. PaneID empty means the
// session's first pane (the agent). Path empty means a new file in the
// daemon's recordings directory; otherwise it must be absolute and must not
// exist.
type RecordStartRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId,omitempty"`
	Path      string `json:"path,omitempty"`
}

// RecordingInfo is one recording.
type RecordingInfo struct {
	SessionID string    `json:"sessionId"`
	PaneID    string    `json:"paneId"`
	Path      string    `json:"path"`
	StartedAt time.Time `json:"startedAt"`
	// Bytes is the file's size so far.
	Bytes int64 `json:"bytes"`
	// Gaps is how many gap markers the file has: places output was dropped
	// because the recorder fell behind. Dropped is how many chunks.
	Gaps    uint64 `json:"gaps,omitempty"`
	Dropped uint64 `json:"dropped,omitempty"`
	// Active is false once the file is closed; Reason then says why.
	Active bool   `json:"active"`
	Reason string `json:"reason,omitempty"`
}

// RecordStartResponse answers [VerbRecordStart].
type RecordStartResponse struct {
	Recording RecordingInfo `json:"recording"`
}

// RecordStopRequest ends a recording. PaneID empty means the session's only
// recording.
type RecordStopRequest struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId,omitempty"`
}

// RecordStopResponse answers [VerbRecordStop] with the closed recording.
type RecordStopResponse struct {
	Recording RecordingInfo `json:"recording"`
}

// RecordListRequest is empty.
type RecordListRequest struct{}

// RecordListResponse lists the recordings in progress, and Dir, where one
// started without a path goes.
type RecordListResponse struct {
	Recordings []RecordingInfo `json:"recordings"`
	Dir        string          `json:"dir,omitempty"`
}

// PaneOutputEvent is [EventPaneOutput]'s payload.
type PaneOutputEvent struct {
	SessionID string        `json:"sessionId"`
	PaneID    string        `json:"paneId"`
	Damage    []pane.Region `json:"damage,omitempty"`
	// Data is the pane's output bytes, for a REMOTE client that has no backend
	// of its own and so cannot repaint from damage. An in-process renderer
	// (the Console) reads the grid through session.Manager.Backend instead and
	// ignores this field. Base64 on the wire, by encoding/json's []byte rule.
	Data []byte `json:"data,omitempty"`
	// Seq increases per pane. A gap tells a client it missed events and should
	// re-fetch a snapshot rather than paint a hole.
	Seq uint64 `json:"seq,omitempty"`
}

// PaneExitEvent is [EventPaneExit]'s payload.
type PaneExitEvent struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId"`
	ExitCode  int    `json:"exitCode"`
	// ExitErr is why it ended, when it ended badly.
	ExitErr string `json:"exitErr,omitempty"`
}

// LayoutEvent is [EventLayout]'s payload. PaneID is the pane the change was
// about, when there was one; a client repaints the whole session either way.
type LayoutEvent struct {
	SessionID string `json:"sessionId"`
	PaneID    string `json:"paneId,omitempty"`
}

// ResyncEvent is [EventResync]'s payload: the daemon dropped Dropped events for
// this attachment, and the client must repaint from snapshot.fetch.
//
// An empty SessionID means every session the connection follows: the daemon's
// broadcast queue is per connection, so a drop there cannot be pinned to one.
type ResyncEvent struct {
	SessionID string `json:"sessionId"`
	// PaneID is set when the gap is known to be one pane's output, which is
	// the pane the client must re-fetch; empty means the gap is session-wide
	// and every pane is suspect.
	PaneID   string `json:"paneId,omitempty"`
	AttachID string `json:"attachId,omitempty"`
	Dropped  uint64 `json:"dropped,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// PaneStateEvent is [EventPaneState]'s payload: the signal the Inbox rests on.
type PaneStateEvent struct {
	SessionID string      `json:"sessionId"`
	PaneID    string      `json:"paneId"`
	State     fleet.State `json:"state"`
	Reason    string      `json:"reason,omitempty"`
}

// SessionClosedEvent is [EventSessionClosed]'s payload.
type SessionClosedEvent struct {
	SessionID string `json:"sessionId"`
}

// ShuttingDownEvent is [EventShuttingDown]'s payload.
type ShuttingDownEvent struct {
	Reason string `json:"reason,omitempty"`
}

// VerbSpec describes one verb's payload types. The table exists so that tests
// can round-trip every verb without a hand-maintained list going stale, and so
// the server can reject an unknown verb before a handler sees it.
type VerbSpec struct {
	NewRequest  func() any
	NewResponse func() any
}

// Verbs is the complete verb table. Adding a verb means adding a line here.
var Verbs = map[Verb]VerbSpec{
	VerbHello:            {func() any { return new(HelloRequest) }, func() any { return new(HelloResponse) }},
	VerbPing:             {func() any { return new(PingRequest) }, func() any { return new(PingResponse) }},
	VerbSessionCreate:    {func() any { return new(SessionCreateRequest) }, func() any { return new(SessionCreateResponse) }},
	VerbSessionList:      {func() any { return new(SessionListRequest) }, func() any { return new(SessionListResponse) }},
	VerbSessionKill:      {func() any { return new(SessionKillRequest) }, func() any { return new(SessionKillResponse) }},
	VerbSessionWorkspace: {func() any { return new(SessionWorkspaceRequest) }, func() any { return new(SessionWorkspaceResponse) }},
	VerbPaneCreate:       {func() any { return new(PaneCreateRequest) }, func() any { return new(PaneCreateResponse) }},
	VerbPaneWrite:        {func() any { return new(PaneWriteRequest) }, func() any { return new(PaneWriteResponse) }},
	VerbPaneInput:        {func() any { return new(PaneInputRequest) }, func() any { return new(PaneInputResponse) }},
	VerbPaneResize:       {func() any { return new(PaneResizeRequest) }, func() any { return new(PaneResizeResponse) }},
	VerbPaneClose:        {func() any { return new(PaneCloseRequest) }, func() any { return new(PaneCloseResponse) }},
	VerbPaneFocus:        {func() any { return new(PaneFocusRequest) }, func() any { return new(PaneFocusResponse) }},
	VerbPaneZoom:         {func() any { return new(PaneZoomRequest) }, func() any { return new(PaneZoomResponse) }},
	VerbSplitRatio:       {func() any { return new(SplitRatioRequest) }, func() any { return new(SplitRatioResponse) }},
	VerbAttach:           {func() any { return new(AttachRequest) }, func() any { return new(AttachResponse) }},
	VerbDetach:           {func() any { return new(DetachRequest) }, func() any { return new(DetachResponse) }},
	VerbSnapshotFetch:    {func() any { return new(SnapshotFetchRequest) }, func() any { return new(SnapshotFetchResponse) }},
	VerbShutdown:         {func() any { return new(ShutdownRequest) }, func() any { return new(ShutdownResponse) }},

	VerbDaemonUpgrade: {func() any { return new(DaemonUpgradeRequest) }, func() any { return new(DaemonUpgradeResponse) }},

	VerbRecordStart: {func() any { return new(RecordStartRequest) }, func() any { return new(RecordStartResponse) }},
	VerbRecordStop:  {func() any { return new(RecordStopRequest) }, func() any { return new(RecordStopResponse) }},
	VerbRecordList:  {func() any { return new(RecordListRequest) }, func() any { return new(RecordListResponse) }},
}

// KnownVerb reports whether v is in the table.
func KnownVerb(v Verb) bool { _, ok := Verbs[v]; return ok }

// ---------------------------------------------------------------------------
// Codec
// ---------------------------------------------------------------------------

// MaxFrameBytes caps one frame. A snapshot of a very large grid is the biggest
// legitimate frame; the cap exists so that a corrupt stream cannot make the
// daemon allocate without bound.
const MaxFrameBytes = 16 << 20

// ErrFrameTooLarge is returned when a frame exceeds [MaxFrameBytes].
var ErrFrameTooLarge = errors.New("daemon: frame exceeds maximum size")

// Encoder writes newline-delimited JSON frames. It is safe for concurrent use:
// the daemon pushes events from its own goroutines while answering requests, and
// two interleaved half-frames would desynchronise the stream permanently.
type Encoder struct {
	mu sync.Mutex
	w  io.Writer
}

// NewEncoder returns an encoder over w.
func NewEncoder(w io.Writer) *Encoder { return &Encoder{w: w} }

// Encode writes one frame followed by a newline.
func (e *Encoder) Encode(f *Frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("daemon: marshal frame: %w", err)
	}
	if len(b)+1 > MaxFrameBytes {
		return ErrFrameTooLarge
	}
	b = append(b, '\n')
	e.mu.Lock()
	defer e.mu.Unlock()
	_, err = e.w.Write(b)
	return err
}

// Decoder reads newline-delimited JSON frames. Not safe for concurrent use; one
// connection has exactly one reader.
type Decoder struct {
	r *bufio.Reader
}

// NewDecoder returns a decoder over r.
func NewDecoder(r io.Reader) *Decoder {
	return &Decoder{r: bufio.NewReaderSize(r, 64<<10)}
}

// Decode reads the next frame. It returns io.EOF at a clean end of stream.
func (d *Decoder) Decode() (*Frame, error) {
	for {
		line, err := d.readLine()
		if err != nil {
			return nil, err
		}
		if len(line) == 0 {
			// A blank keepalive line is legal and carries nothing. This is a
			// loop, not recursion: a peer that sends nothing but newlines would
			// otherwise grow the stack until the runtime kills the daemon.
			continue
		}
		var f Frame
		if err := json.Unmarshal(line, &f); err != nil {
			return nil, fmt.Errorf("daemon: decode frame: %w", err)
		}
		return &f, nil
	}
}

// readLine returns the next newline-delimited, space-trimmed line.
func (d *Decoder) readLine() ([]byte, error) {
	var line []byte
	for {
		chunk, err := d.r.ReadSlice('\n')
		if len(line)+len(chunk) > MaxFrameBytes {
			return nil, ErrFrameTooLarge
		}
		line = append(line, chunk...)
		if err == nil {
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(trimSpace(line)) == 0 {
				return nil, io.EOF
			}
			break
		}
		return nil, err
	}
	return trimSpace(line), nil
}

func trimSpace(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	return b
}

// MarshalPayload encodes a typed payload for a frame. A nil payload encodes to
// nothing, not to "null".
func MarshalPayload(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("daemon: marshal payload: %w", err)
	}
	return json.RawMessage(b), nil
}

// UnmarshalPayload decodes a frame's payload into v. An absent payload leaves v
// at its zero value rather than erroring, so an empty request struct need not be
// sent at all.
func UnmarshalPayload(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("daemon: decode payload: %w", err)
	}
	return nil
}
