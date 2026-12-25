package daemon

// upgrade.go is the daemon half of "a session survives the daemon being
// restarted": the seam an in-place re-exec sits behind, and the verb that
// drives it. The mechanism and the reasoning are in internal/session's
// handoff.go; this file is about who may ask for it and what they are told.
//
// The seam exists because the answer is not the same on every platform and the
// difference is not a detail. On Unix the daemon can replace its own process
// image with execve, keeping its pid, its children and its open descriptors, so
// the agents genuinely survive. On Windows there is no execve, so the daemon
// starts a SUCCESSOR process and hands it each pane's ConPTY handles
// (upgrade_windows.go, docs/ADR-002-windows-upgrade.md): the agents survive,
// the daemon's pid changes. [Upgrader.Supported] is how a platform that cannot
// do either reaches the user as a sentence instead of as a silent no-op.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/Dukotah/hv/internal/session"
)

// Upgrade errors.
var (
	// ErrUpgradeUnsupported means this platform cannot hand running panes to a
	// new process. It always travels with a specific reason.
	ErrUpgradeUnsupported = errors.New("daemon: this platform cannot restart the daemon without restarting its agents")
	// ErrNoUpgrader means the daemon was built without one, so the verb is
	// wired but has nothing behind it.
	ErrNoUpgrader = errors.New("daemon: this daemon was started without an upgrader")
)

// HandoffSource is the Manager side of an upgrade. *session.Mux implements it.
//
// It is an interface rather than the concrete type for the usual reason — the
// daemon owns no panes — and for one specific one: the upgrade's failure paths
// are the interesting half, and a test needs to be able to make PrepareHandoff
// fail and the exec fail independently.
type HandoffSource interface {
	// PrepareHandoff fences the panes and returns the handoff plus the files
	// that must stay open until the exec. On success the Manager is quiesced
	// and the caller MUST either exec or abort.
	PrepareHandoff() (*session.Handoff, []*os.File, error)
	// AbortHandoff restarts the pumps and restores close-on-exec. Idempotent.
	AbortHandoff() error
}

// Upgrader replaces the daemon in place.
type Upgrader interface {
	// Supported reports whether an in-place upgrade is possible here, and when
	// it is not, the specific reason to show the user. The reason is never
	// empty when ok is false.
	Supported() (ok bool, reason string)

	// Upgrade hands this daemon's panes to a fresh image of itself.
	//
	// On success it DOES NOT RETURN: the process image has been replaced. Every
	// error return therefore means the upgrade did not happen AND the daemon is
	// back to normal service — the implementation is required to abort the
	// handoff before reporting, because a caller has no way to do it afterwards.
	Upgrade(ctx context.Context) error
}

// UpgradeConfig configures [NewUpgrader]. Only Source is required.
type UpgradeConfig struct {
	// Source is the Manager whose panes are handed over.
	Source HandoffSource
	// Exe is the binary the new image runs. Empty means os.Executable(), which
	// is what makes `hv upgrade` pick up a replaced binary at the same path.
	Exe string
	// Args is the new image's argv. Empty means os.Args, so the new daemon is
	// started exactly as this one was.
	Args []string
	// Env is the new image's environment. Empty means os.Environ(). The
	// handoff variables are always rewritten, never inherited.
	Env []string
	// Exec is injectable so a test can drive every failure path without
	// replacing its own process image. Empty means syscall.Exec. Unix only.
	Exec func(argv0 string, argv []string, env []string) error
	// Exit ends this process once a Windows successor has taken the panes.
	// Injectable for tests. Empty means os.Exit. Windows only.
	Exit func(code int)
}

// NewUpgrader returns this platform's upgrader. It never returns nil: on a
// platform that cannot do it, the returned value refuses with a reason.
func NewUpgrader(cfg UpgradeConfig) Upgrader { return newUpgrader(cfg) }

// unsupportedUpgrader refuses with a fixed reason. It is the Windows
// implementation and the fallback for any future platform without an execve.
type unsupportedUpgrader struct{ reason string }

func (u unsupportedUpgrader) Supported() (bool, string) { return false, u.reason }

func (u unsupportedUpgrader) Upgrade(context.Context) error {
	return errors.New(u.reason)
}

// upgradeAnswerGrace is how long the handler waits before quiescing the panes,
// so the Accepted response reaches the client first. It mirrors the shutdown
// verb's delay and exists for the same reason: the exec closes every socket, so
// a response still queued behind it is a response the client never sees and a
// client that cannot tell "accepted" from "the daemon died".
const upgradeAnswerGrace = 25 * time.Millisecond

// daemonUpgrade serves [VerbDaemonUpgrade].
//
// It answers FIRST and acts afterwards, like the shutdown verb, because success
// is unreportable: on a successful upgrade this process image no longer exists.
//
// Note what it does NOT do. It does not take an executable path, an argv or an
// environment from the client. Whoever reaches this socket can already type
// into the user's agents, so this is not an escalation — but "re-exec me as
// /tmp/x" would turn a channel for keystrokes into one for choosing what binary
// the user's daemon becomes, and nothing needs that. The new image is this
// binary at this path, which is exactly what makes `hv upgrade` pick up a
// replaced hv and nothing else.
func (h *managerHandlers) daemonUpgrade(_ context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req DaemonUpgradeRequest
	if err := UnmarshalPayload(payload, &req); err != nil {
		return nil, &Error{Code: CodeBadRequest, Message: err.Error()}
	}
	up := h.srv.opts.Upgrader
	if up == nil {
		return nil, &Error{
			Code: CodeUnimplemented,
			Message: ErrNoUpgrader.Error() +
				": restart it by hand, which will end the panes running in it",
		}
	}
	if ok, why := up.Supported(); !ok {
		// CodeUnimplemented, not CodeInternal: nothing is broken, this platform
		// simply cannot do it, and the reason is the useful part of the answer.
		return nil, &Error{Code: CodeUnimplemented, Message: why}
	}

	n := 0
	if h.srv.SessionCount != nil {
		n = h.srv.SessionCount()
	}
	reason := req.Reason
	if reason == "" {
		reason = "no reason given"
	}
	h.log.Info("hv daemon: in-place upgrade requested", "reason", reason, "sessions", n)

	go func() {
		time.Sleep(upgradeAnswerGrace)
		// A recording's file does not survive the exec. Close each with a
		// marker; with Record.All the new image starts new ones.
		h.srv.stopAllRecordings("the hv daemon was upgraded in place")
		// Not the request's context: it is cancelled when this connection
		// drops, and the point of the exercise is to survive that.
		if err := up.Upgrade(context.Background()); err != nil {
			// Upgrade is contracted to have aborted the handoff before
			// returning, so the daemon is serving normally again. Say so, or a
			// user watching the log cannot tell a refused upgrade from a
			// half-done one.
			h.log.Error("hv daemon: in-place upgrade failed; the panes are still running here", "err", err)
		}
	}()
	return &DaemonUpgradeResponse{Accepted: true, PID: serverPID(), Sessions: n, NewProcess: upgradeStartsNewProcess}, nil
}
