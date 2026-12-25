package session

// handoff.go is how a session survives the daemon being restarted.
//
// # Why a re-exec and not a save file
//
// A pane is a CHILD PROCESS of the daemon holding a PTY master fd. Neither of
// those can be recreated from bytes on disk: a child cannot be re-parented to a
// process that did not fork it, and a dead child cannot be revived at all. So
// "persist the sessions and reload them" can only ever RESPAWN the agents —
// which from the user's chair is the same thing as losing them, because the
// agent's conversation, its tool state and its half-finished edit are in its
// memory, not in hv's.
//
// The one mechanism on Unix that keeps the processes is execve on ourselves.
// syscall.Exec replaces the daemon's process image while keeping its pid, so
// the children stay children, and keeps its open file descriptors, so the PTY
// masters stay open. The new image is handed this [Handoff] — the layout, the
// commands, the grids, and the fd number each master will be at — and rebuilds
// the Mux around processes that never noticed. The agents are not restarted.
// They are not even paused for more than the exec.
//
// # What is NOT carried, and why that is the right answer
//
// Attached CLIENTS are dropped. Every client socket is close-on-exec, so at the
// instant of the exec every attached console sees a clean EOF and reconnects.
// That is deliberate: a client is cheap — a terminal, a snapshot fetch and a
// repaint — and a pane is not. Threading live client connections through an
// exec would mean re-deriving each one's attachment, subscription and viewport
// from inherited fds, for no gain over the reconnect a console already has to
// handle when a user closes a laptop lid.
//
// The child's ENVIRONMENT is not carried either. It is not needed to adopt a
// running process, and an agent's environment is the most likely place in a
// session for an API token to be sitting; a handoff that copied it would be
// writing credentials into a file for no reason.
//
// # The fence that keeps output exact
//
// Terminal bytes are not idempotent: a lost chunk corrupts the grid and a
// replayed chunk corrupts it twice over. The handoff is exact because of one
// ordering rule, enforced in [Mux.PrepareHandoff]:
//
//	stop every pane's output pump FIRST, and only then take its snapshot.
//
// Once a pump has stopped, every byte it ever read from the PTY has been handed
// to the emulator, so the snapshot contains all of them; and every byte the
// program has written since is still sitting in the kernel's PTY buffer, which
// the exec does not disturb, so the new image reads it exactly once. There is
// no window in between, because the stop is a fence and not a request: see
// ptyRunner.quiesce, which arms a read deadline and then WAITS for the pump
// goroutine to return.
//
// That fence is also why the daemon's panes must be owned by this package's own
// [ptyRunner] rather than by pane.Start. *pane.Pane deliberately exposes
// neither its PTY nor a way to pause its pump, so a pane started by it can be
// snapshotted but cannot be fenced, and a handoff that cannot fence is a
// handoff that silently eats the last frame before the upgrade.
// [Mux.PrepareHandoff] refuses such a pane by name rather than guessing.

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Dukotah/hv/internal/layout"
)

// HandoffVersion is the handoff format this build writes and the only one it
// reads. It is NOT the snapshot version (pane.SnapshotVersion) and not the
// layout version (layout.Version); all three are carried and all three are
// checked, because a build can change any one of them alone.
const HandoffVersion = 1

// Handoff errors.
var (
	// ErrHandoffVersion means the handoff was written by a NEWER hv. It is
	// refused outright rather than half-applied: a half-restored handoff is a
	// daemon that believes it owns panes it has mis-wired, and the fds it would
	// then read are whatever the newer build put there. Starting clean loses
	// the agents, which is bad; adopting a format we do not understand can
	// write a client's keystrokes into the wrong agent, which is worse.
	ErrHandoffVersion = errors.New("session: handoff was written by a newer hv")
	// ErrHandoffUnsupported means the version is one this build does not
	// implement (an older format that was never shipped, or zero).
	ErrHandoffUnsupported = errors.New("session: handoff version is not supported by this build")
	// ErrHandoffForeign means the handoff was prepared in a different process.
	// The fd numbers in a handoff are only meaningful inside the process image
	// that cleared their close-on-exec flag, so adopting one from elsewhere
	// would attach panes to whatever those numbers happen to name here.
	ErrHandoffForeign = errors.New("session: handoff was prepared for a different process")
	// ErrNoHandoff means no handoff was passed to this image.
	ErrNoHandoff = errors.New("session: no handoff was passed to this process")
	// ErrHandoffInProgress means a handoff is being prepared, so the Manager is
	// refusing mutations that would start a process the handoff cannot describe.
	ErrHandoffInProgress = errors.New("session: a daemon handoff is in progress")
	// ErrHandoffUnsupportedPlatform means this platform cannot hand panes to a
	// new daemon at all. Unix (exec) and Windows (a successor process) both can.
	ErrHandoffUnsupportedPlatform = errors.New("session: panes cannot be handed to a new process image on this platform")
	// ErrNotHandoffCapable means a pane's runner does not own its PTY, so it
	// cannot be fenced or passed on. See the fence note in this file's header.
	ErrNotHandoffCapable = errors.New("session: pane's runner cannot be handed to a new process image")
)

// Handoff is everything a new process image needs to adopt a running daemon's
// panes. It travels through a file descriptor, not through disk: see
// internal/daemon's upgrader, which writes it to an unlinked temp file and
// passes the fd, so the grids never appear in the filesystem namespace.
type Handoff struct {
	// Version is [HandoffVersion]. Checked before anything else is read.
	Version int `json:"v"`
	// PID is the process the handoff was prepared in. The exec keeps the pid,
	// so an adopting image compares it with its own and refuses a mismatch —
	// see [ErrHandoffForeign].
	PID int `json:"pid"`
	// HV identifies the build that wrote it, for logs only. A reader MUST NOT
	// refuse a handoff because the string differs: that is what Version is for.
	HV string `json:"hv,omitempty"`
	// Written is when it was prepared, so a log can say how long the gap was.
	Written time.Time `json:"written"`
	// Successor is the process the handoff was prepared FOR, on Windows, where
	// the new daemon is a new process and PID is its predecessor. Handle values
	// in [WinPane] are only meaningful inside that one process, so an adopter
	// whose pid is not this refuses with [ErrHandoffForeign]. Zero on Unix,
	// where the exec keeps the pid and PID is the check.
	Successor int `json:"successor,omitempty"`
	// NextSession is the Mux's session-id counter, carried so the new image
	// cannot mint a session id that already exists.
	NextSession uint64 `json:"nextSession,omitempty"`

	Sessions []HandoffSession `json:"sessions,omitempty"`
}

// HandoffSession is one session's state.
type HandoffSession struct {
	ID      ID        `json:"id"`
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
	// Origin is what started the session (CreateSpec.Origin). Absent from a
	// handoff an older build wrote, which reads as a person's session.
	Origin string `json:"origin,omitempty"`
	// BaseCols/BaseRows is the viewport with no client attached. Per-client
	// viewports are deliberately NOT carried: every client is dropped by the
	// exec, and a viewport that is never given back would clamp the session to
	// the size of a console that is no longer there.
	BaseCols int `json:"baseCols"`
	BaseRows int `json:"baseRows"`
	// NextPane is the session's pane-id counter.
	NextPane uint64 `json:"nextPane,omitempty"`
	// Layout is layout.Set.Encode: the whole workspace set, including focus,
	// zoom and float rectangles. It carries its own version, which FromDoc
	// checks, so a layout written by a newer build is refused there.
	Layout json.RawMessage `json:"layout"`
	Panes  []HandoffPane   `json:"panes,omitempty"`
}

// HandoffPane is one pane's state.
type HandoffPane struct {
	ID      PaneID   `json:"id"`
	Command []string `json:"command"`
	// Dir is the pane's working directory. It is not needed to adopt a running
	// child — the child already has it — and is carried so a log, and the
	// respawn fallback this format leaves room for, can name it.
	Dir             string `json:"dir,omitempty"`
	Title           string `json:"title,omitempty"`
	Cols            int    `json:"cols"`
	Rows            int    `json:"rows"`
	ScrollbackLines int    `json:"scrollback,omitempty"`
	// PID is the child. The proof that a handoff worked is that this value is
	// unchanged afterwards and the process is still the same one.
	PID int `json:"pid,omitempty"`

	// MasterFD and SlaveFD are the fd numbers the PTY pair will be at in the
	// new image. Both ends are passed: the daemon holds the slave open for the
	// pane's life, exactly as *pane.Pane does, so that a child which closes its
	// own stdio does not take the PTY down with it. Zero/absent means the pane
	// has no PTY left, which is only legal when Exited is true.
	MasterFD int `json:"masterFd,omitempty"`
	SlaveFD  int `json:"slaveFd,omitempty"`

	// Win is the Windows form of MasterFD/SlaveFD: the ConPTY's handles, as
	// values in the successor process they were duplicated into. Nil on Unix.
	Win *WinPane `json:"win,omitempty"`

	// Exited, ExitErr and ExitCode carry a pane whose program is already dead.
	// Such a pane is still part of the layout and its last grid is still
	// readable, which is the whole reason a dead pane is not dropped here.
	Exited   bool   `json:"exited,omitempty"`
	ExitErr  string `json:"exitErr,omitempty"`
	ExitCode int    `json:"exitCode,omitempty"`

	// Snapshot is pane.EncodeSnapshot of the pane's grid, taken AFTER its pump
	// was fenced. It carries its own version and DecodeSnapshot refuses a newer
	// one, in which case the pane is adopted with a clean grid and repaints
	// from the program — ADR-001's "unknown version => clean repaint" rule.
	Snapshot []byte `json:"snapshot,omitempty"`
}

// WinPane is what keeps a Windows pane alive across a handoff: the handles
// behind its pseudoconsole (see internal/winconpty for why the signal pipe is
// the one that matters) and the agent's process handle. Every value is a
// handle in the [Handoff.Successor] process.
type WinPane struct {
	// In is the write end of the console's input pipe, Out the read end of its
	// output pipe.
	In  uint64 `json:"in"`
	Out uint64 `json:"out"`
	// Signal, Reference and Conhost are winconpty.Handles.
	Signal    uint64 `json:"signal"`
	Reference uint64 `json:"ref"`
	Conhost   uint64 `json:"conhost"`
	// Process is the agent's process handle, so the adopter can wait for it
	// and read its real exit code.
	Process uint64 `json:"process"`
}

// Live reports whether this pane still has a process and a PTY to adopt.
func (p HandoffPane) Live() bool { return !p.Exited && (p.MasterFD > 0 || p.Win != nil) }

// EncodeHandoff serialises a handoff. It stamps the version itself, so a caller
// cannot forget to.
func EncodeHandoff(h *Handoff) ([]byte, error) {
	if h == nil {
		return nil, errors.New("session: nil handoff")
	}
	cp := *h
	cp.Version = HandoffVersion
	b, err := json.Marshal(&cp)
	if err != nil {
		return nil, fmt.Errorf("session: encode handoff: %w", err)
	}
	return b, nil
}

// DecodeHandoff parses a handoff and checks its version BEFORE anything else.
//
// The order matters: a newer build may have changed what an existing field
// means, so a decode that succeeded field-by-field and only then looked at the
// version would already have made decisions on reinterpreted data.
func DecodeHandoff(b []byte) (*Handoff, error) {
	var probe struct {
		Version int `json:"v"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return nil, fmt.Errorf("session: decode handoff: %w", err)
	}
	switch {
	case probe.Version > HandoffVersion:
		return nil, fmt.Errorf("%w: got %d, understand %d", ErrHandoffVersion, probe.Version, HandoffVersion)
	case probe.Version != HandoffVersion:
		return nil, fmt.Errorf("%w: got %d, understand %d", ErrHandoffUnsupported, probe.Version, HandoffVersion)
	}
	var h Handoff
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("session: decode handoff: %w", err)
	}
	for i := range h.Sessions {
		// "null" as well as absent: a json.RawMessage marshals a nil value as
		// the four bytes "null", so a length check alone would let a session
		// with no tree through to layout.Decode and report the wrong problem.
		if lay := string(h.Sessions[i].Layout); lay == "" || lay == "null" {
			return nil, fmt.Errorf("session: decode handoff: session %s has no layout", h.Sessions[i].ID)
		}
		if _, err := layout.Decode(h.Sessions[i].Layout); err != nil {
			return nil, fmt.Errorf("session: decode handoff: session %s layout: %w", h.Sessions[i].ID, err)
		}
	}
	return &h, nil
}

// AdoptReport says what an adoption actually managed, because "the daemon came
// back" and "your agents came back" are different claims and a user is owed the
// difference.
type AdoptReport struct {
	// Adopted is true only when a handoff was present AND accepted.
	Adopted bool
	// Sessions and Panes are how many came across alive.
	Sessions int
	Panes    int
	// Dead is how many panes came across as already-exited grids.
	Dead int
	// Gap is how long the handoff took, prepared-to-adopted.
	Gap time.Duration
	// Problems are per-pane failures that did not stop the adoption: a pane
	// whose snapshot would not decode, or whose child the previous image had
	// already reaped. Each one is a pane that came back degraded, and the
	// daemon logs them rather than hiding them behind a clean start.
	Problems []string
}

// Line is a one-line summary for a daemon log.
func (r AdoptReport) Line() string {
	if !r.Adopted {
		return "no handoff: started with no sessions"
	}
	return fmt.Sprintf("adopted %d session(s), %d live pane(s), %d dead pane(s) after a %s gap; %d problem(s)",
		r.Sessions, r.Panes, r.Dead, r.Gap.Round(time.Millisecond), len(r.Problems))
}
