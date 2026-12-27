package daemon

// This file is Phase 2e's half of the daemon: the handler set that turns the
// transport+protocol engine in server.go into a thing that actually serves
// panes. Everything here is written against the [session.Manager] INTERFACE and
// nothing else — the daemon owns no pane, no layout tree and no PTY, and if it
// ever grows one there are two sources of truth about which panes exist.
//
// Three rules shape the whole file, and every one of them is a rule about what
// must NOT happen:
//
//  1. A PANE OUTLIVES ITS CLIENTS. Nothing in here calls Kill or ClosePane
//     except the two verbs that mean exactly that. Detach, a dropped socket,
//     context cancellation and server shutdown unsubscribe and forget a
//     viewport; they never touch a process. TestHardDisconnectDoesNotKillPanes
//     is the test that is the point of the whole project.
//
//  2. A SLOW SUBSCRIBER MUST NOT BLOCK THE MANAGER, WHICH MUST NOT BLOCK THE
//     PANE. The chain from a pane's output pump to a client's socket is:
//     Manager -> subscription channel -> [attachment.reader] -> bounded
//     per-attachment queue -> [attachment.writer] -> deadline-bounded socket
//     write. Every link is buffered and every enqueue is non-blocking. The
//     reader NEVER writes to a socket, because a socket write is the one thing
//     here that can stall; when the queue overflows events are dropped, counted
//     and the client is told to repaint from a snapshot ([EventResync]).
//
//  3. A MANAGER ERROR IS A PROTOCOL ERROR WITH THE RIGHT CODE. An unknown
//     session is [CodeNotFound], never [CodeInternal] — see [protoError] and
//     reclassify.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Defaults for the event path.
const (
	// defaultEventQueue is how many events one attachment may have in flight
	// toward its socket before the daemon starts dropping them. It is per
	// attachment, so one wedged client costs one queue.
	defaultEventQueue = 256

	// resyncFlush bounds how long a client waits to hear that it missed
	// events. A drop is only recoverable if the client learns about it, and the
	// learning cannot ride on the next event (there may not be one).
	resyncFlush = 25 * time.Millisecond

	// backendCallGrace bounds a call into a pane backend. Paste is documented
	// as a blocking method family (it writes into the backend's input pipe,
	// which the pane drains), so a pane that has stopped draining must not park
	// a handler goroutine forever and with it the connection's teardown.
	backendCallGrace = 10 * time.Second

	// managerQueryGrace bounds the Manager calls the daemon makes on its own
	// behalf — counting sessions for a ping, forgetting a viewport after a
	// disconnect — where there is no client context to inherit.
	managerQueryGrace = 5 * time.Second
)

// notFoundError lets a [session.Manager] mark an error as "no such session or
// pane" without the two packages sharing a sentinel (session cannot import
// daemon; daemon must not depend on a concrete Manager). Implement it, or wrap
// fs.ErrNotExist or layout.ErrNotFound, and the daemon answers [CodeNotFound].
//
// A Manager that does none of those is still handled: see reclassify.
type notFoundError interface{ NotFound() bool }

// badRequestError lets a Manager mark an error as the caller's fault, answered
// as [CodeBadRequest] rather than [CodeInternal].
type badRequestError interface{ BadRequest() bool }

// managerHandlers is the handler set. One per server.
type managerHandlers struct {
	srv   *Server
	mgr   session.Manager
	log   *slog.Logger
	queue int
	// held is every (client, session) viewport this daemon has registered with
	// the Manager, so every one of them is given back.
	held *viewportHolds
}

// viewportHolds remembers which client viewports the daemon has told the
// Manager about, so that each one is released exactly once.
//
// It exists because a viewport can be registered by TWO verbs — attach with a
// size, and pane.resize — and the Manager's smallest-attached-viewport rule
// means a size that is never given back clamps the session to a client that is
// no longer here. Tracking it on the attachment alone loses the pane.resize
// case (attach with no size, then resize) and the "resized without attaching"
// case entirely; both are released here, the first on detach and both on the
// connection closing.
type viewportHolds struct {
	h  *managerHandlers
	mu sync.Mutex
	m  map[*Conn]map[session.ID]bool
}

// hold records that conn's viewport is registered for id, and arranges for it
// to be released when the connection goes away however it goes away.
func (v *viewportHolds) hold(conn *Conn, id session.ID) {
	if conn == nil {
		return
	}
	v.mu.Lock()
	if v.m == nil {
		v.m = map[*Conn]map[session.ID]bool{}
	}
	byID, watching := v.m[conn]
	if !watching {
		byID = map[session.ID]bool{}
		v.m[conn] = byID
	}
	byID[id] = true
	v.mu.Unlock()
	if !watching {
		// One watcher per connection, not per hold. It ends when the
		// connection does, and it releases viewports — it never touches a pane.
		go func() {
			<-conn.Done()
			v.releaseAll(conn)
		}()
	}
}

// release gives one viewport back. It is a no-op when there is no hold, so
// detach, a disconnect and a server shutdown can all call it.
func (v *viewportHolds) release(conn *Conn, id session.ID) {
	v.mu.Lock()
	byID := v.m[conn]
	if !byID[id] {
		v.mu.Unlock()
		return
	}
	delete(byID, id)
	// The connection's (now possibly empty) entry stays until the connection
	// closes: its presence is what records that a watcher goroutine is already
	// waiting on it, so removing it here would start a second one on the next
	// hold.
	v.mu.Unlock()
	v.forget(conn, id)
}

func (v *viewportHolds) releaseAll(conn *Conn) {
	v.mu.Lock()
	byID := v.m[conn]
	ids := make([]session.ID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	delete(v.m, conn)
	v.mu.Unlock()
	for _, id := range ids {
		v.forget(conn, id)
	}
}

// forget is the one place that tells the Manager a client no longer constrains
// a session. Zero means "this client is gone", which is what [AttachRequest]
// documents and what session.Mux implements (Resize with a non-positive size
// deletes the client).
func (v *viewportHolds) forget(conn *Conn, id session.ID) {
	// The connection's context is likely already cancelled, so this gets a
	// bounded context of its own.
	ctx, cancel := context.WithTimeout(context.Background(), managerQueryGrace)
	defer cancel()
	if err := v.h.mgr.Resize(ctx, id, clientKey(conn), 0, 0); err != nil {
		v.h.log.Debug("hv daemon: could not release a client viewport",
			"conn", conn.ID, "session", id, "err", err)
	}
}

// stillAttached reports whether conn has any OTHER attachment to id, which is
// what decides whether a detach may give the viewport back: one connection may
// hold two attachments to one session, and it still constrains it.
func stillAttached(conn *Conn, id session.ID) bool {
	for _, sid := range conn.Attachments() {
		if sid == string(id) {
			return true
		}
	}
	return false
}

// RegisterManagerHandlers maps every pane and session verb onto mgr.
//
// It is called for you by [NewServer] when [ServerOptions].Manager is set; it is
// exported so cmd/hv can wire a server it built another way, and so a test can
// swap a Manager in. It uses [Server.Replace] rather than [Server.Handle]
// deliberately: hello, ping and shutdown are already registered as builtins,
// and this must be callable over the top of them without panicking.
//
// hello and ping are left exactly as server.go defines them. Shutdown is left
// as the builtin too — it refuses without Force while sessions are alive, and
// it stops the server without touching a pane — and this only teaches it to
// count sessions by giving the server a [Server.SessionCount] backed by mgr.
func RegisterManagerHandlers(s *Server, mgr session.Manager) {
	if s == nil || mgr == nil {
		return
	}
	h := &managerHandlers{srv: s, mgr: mgr, log: s.log, queue: s.opts.EventQueue}
	h.held = &viewportHolds{h: h}
	if h.log == nil {
		h.log = slog.Default()
	}
	if h.queue <= 0 {
		h.queue = defaultEventQueue
	}
	if s.SessionCount == nil {
		s.SessionCount = h.sessionCount
	}
	s.Replace(VerbSessionCreate, h.sessionCreate)
	s.Replace(VerbSessionList, h.sessionList)
	s.Replace(VerbSessionKill, h.sessionKill)
	s.Replace(VerbSessionWorkspace, h.sessionWorkspace)
	s.Replace(VerbPaneCreate, h.paneCreate)
	s.Replace(VerbPaneWrite, h.paneWrite)
	s.Replace(VerbPaneInput, h.paneInput)
	s.Replace(VerbPaneResize, h.paneResize)
	s.Replace(VerbPaneClose, h.paneClose)
	s.Replace(VerbPaneFocus, h.paneFocus)
	s.Replace(VerbPaneZoom, h.paneZoom)
	s.Replace(VerbSplitRatio, h.splitRatio)
	s.Replace(VerbAttach, h.attach)
	s.Replace(VerbDetach, h.detach)
	s.Replace(VerbSnapshotFetch, h.snapshotFetch)
	s.Replace(VerbDaemonUpgrade, h.daemonUpgrade)
	s.Replace(VerbRecordStart, h.recordStart)
	s.Replace(VerbRecordStop, h.recordStop)
	s.Replace(VerbRecordList, h.recordList)
	s.rec.mu.Lock()
	s.rec.mgr = mgr
	s.rec.mu.Unlock()
	_, hasWS := mgr.(session.Workspacer)
	s.mu.Lock()
	s.workspaces = hasWS
	s.mu.Unlock()
}

// sessionCount answers the ping and the non-forced shutdown refusal. It uses a
// bounded context of its own: a wedged Manager must not hang a ping.
func (h *managerHandlers) sessionCount() int {
	ctx, cancel := context.WithTimeout(context.Background(), managerQueryGrace)
	defer cancel()
	infos, err := h.mgr.List(ctx)
	if err != nil {
		h.log.Debug("hv daemon: counting sessions failed", "err", err)
		return 0
	}
	return len(infos)
}

// ---------------------------------------------------------------------------
// Session verbs
// ---------------------------------------------------------------------------

func (h *managerHandlers) sessionCreate(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req SessionCreateRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if err := checkViewport("session.create", req.Cols, req.Rows); err != nil {
		return nil, err
	}
	// [SessionCreateRequest] is documented as "starts a session with one
	// initial pane", so First is always set. An empty Command is passed
	// through rather than defaulted here: what a pane runs by default is the
	// Manager's decision, and guessing a shell in two places is how they
	// diverge.
	spec := session.CreateSpec{
		Name:   req.Name,
		Origin: req.Origin,
		Cols:   req.Cols,
		Rows:   req.Rows,
		First: &session.PaneSpec{
			Command: req.Command,
			Dir:     req.CWD,
			Env:     req.Env,
		},
	}
	info, err := h.mgr.Create(ctx, spec)
	if err != nil {
		return nil, h.fail(ctx, err, "", "")
	}
	if len(info.Panes) > 0 {
		h.srv.autoRecord(info.ID, info.Panes[0].ID)
	}
	return &SessionCreateResponse{Session: sessionInfoProto(info)}, nil
}

func (h *managerHandlers) sessionList(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req SessionListRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	infos, err := h.mgr.List(ctx)
	if err != nil {
		return nil, h.fail(ctx, err, "", "")
	}
	out := &SessionListResponse{}
	for _, in := range infos {
		out.Sessions = append(out.Sessions, sessionInfoProto(in))
	}
	h.srv.fillHeld(out.Sessions, time.Now())
	return out, nil
}

func (h *managerHandlers) sessionKill(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req SessionKillRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.ID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "session.kill needs an id"}
	}
	// Force is accepted and not forwarded: [session.Manager].Kill has one
	// behaviour, and its contract already requires killing the whole process
	// tree (a coding agent spawns its own children; signalling the direct child
	// orphans the rest). A client asking for force gets what it would have got
	// anyway, rather than an error about a flag that cannot matter.
	if err := h.mgr.Kill(ctx, session.ID(req.ID)); err != nil {
		return nil, h.fail(ctx, err, session.ID(req.ID), "")
	}
	return &SessionKillResponse{ID: req.ID, Killed: true}, nil
}

// ---------------------------------------------------------------------------
// Pane verbs
// ---------------------------------------------------------------------------

func (h *managerHandlers) paneCreate(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req PaneCreateRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.create needs a sessionId"}
	}
	orient, err := splitOrient(req.Direction)
	if err != nil {
		return nil, err
	}
	id := session.ID(req.SessionID)
	info, merr := h.mgr.NewPane(ctx, id, session.PaneSpec{
		Command: req.Command,
		Dir:     req.CWD,
		Env:     req.Env,
		Target:  session.PaneID(req.SplitFrom),
		Split:   orient,
	})
	if merr != nil {
		return nil, h.fail(ctx, merr, id, session.PaneID(req.SplitFrom))
	}
	h.srv.autoRecord(id, info.ID)
	return &PaneCreateResponse{Pane: paneInfoProto(id, info)}, nil
}

// paneWrite is the one handler with a security rule attached, and it is the
// ADR-001 paste gate's protocol half.
//
// Bracketed data goes to the pane's BACKEND via Paste, never to
// [session.Manager].Write. Only the backend knows whether the program enabled
// DECSET 2004, it is the backend that wraps the payload in the markers, and it
// is on that one path that the sanitiser (markers stripped to a fixpoint, NUL
// removed) lives. Wrapping here and writing raw would be zellij#3865 with a
// prompt injection on top.
//
// A RAW write carrying paste markers is therefore refused rather than passed
// on: a remote client that puts ESC[200~ ... ESC[201~ in a raw write would be
// handing pane.Write a pre-wrapped payload, which bypasses the sanitiser and
// re-opens exactly the injection the gate closes (an embedded end marker turns
// the rest of the clipboard into typed input, with Enter attached). The client
// is told to use Bracketed instead, which is the path that does it safely.
func (h *managerHandlers) paneWrite(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req PaneWriteRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" || req.PaneID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.write needs a sessionId and a paneId"}
	}
	id, pid := session.ID(req.SessionID), session.PaneID(req.PaneID)

	if req.Bracketed {
		backend, ok := h.mgr.Backend(id, pid)
		if !ok {
			return nil, h.fail(ctx, errNoSuchPane, id, pid)
		}
		data := append([]byte(nil), req.Data...)
		// Paste may block on the pane's input pipe; bound it so a pane that
		// stopped draining cannot park this goroutine (and with it the
		// connection's teardown) forever.
		if err := awaitCall(ctx, backendCallGrace, func() error { return backend.Paste(data) }); err != nil {
			return nil, h.fail(ctx, err, id, pid)
		}
		return &PaneWriteResponse{N: len(req.Data)}, nil
	}

	if bytes.Contains(req.Data, []byte(input.PasteStart)) || bytes.Contains(req.Data, []byte(input.PasteEnd)) {
		return nil, &Error{
			Code: CodeBadRequest,
			Message: "a raw write may not contain bracketed-paste markers; " +
				"send the text with bracketed set so the pane's backend wraps and sanitises it",
		}
	}
	// A raw PTY write can block in the OS even after its context ends.
	// Cancel cooperative managers too, but never retry a write of unknown outcome.
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	write := func() error { return h.mgr.Write(writeCtx, id, pid, req.Data) }
	if err := awaitCall(ctx, backendCallGrace, write); err != nil {
		return nil, h.fail(ctx, err, id, pid)
	}
	return &PaneWriteResponse{N: len(req.Data)}, nil
}

// paneInput delivers one key press or mouse event to a pane's backend.
//
// The backend encodes it, never this handler and never the client: only the
// pane's own emulator knows which keyboard and mouse modes the program set.
// SendKey is in the same blocking family as Paste (it writes into the input
// pipe the pane drains), so it gets the same bound.
func (h *managerHandlers) paneInput(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req PaneInputRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" || req.PaneID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.input needs a sessionId and a paneId"}
	}
	if (req.Key == nil) == (req.Mouse == nil) {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.input needs exactly one of key and mouse"}
	}
	id, pid := session.ID(req.SessionID), session.PaneID(req.PaneID)
	backend, ok := h.mgr.Backend(id, pid)
	if !ok {
		return nil, h.fail(ctx, errNoSuchPane, id, pid)
	}
	send := func() error { return backend.SendMouse(*req.Mouse) }
	if req.Key != nil {
		send = func() error { return backend.SendKey(*req.Key) }
	}
	if err := awaitCall(ctx, backendCallGrace, send); err != nil {
		return nil, h.fail(ctx, err, id, pid)
	}
	return &PaneInputResponse{}, nil
}

// paneResize sets THIS CLIENT's viewport for the session.
//
// The client identity is the [Conn] — a connection is a client — which is what
// makes the Manager's smallest-attached-viewport rule work: two clients at
// different sizes must leave the panes at the smaller one, or the bigger client
// draws off the edge of the smaller. [PaneResizeRequest].PaneID is therefore
// informational: it names the pane whose resulting size the response reports,
// not a per-pane size, because a session's panes are tiled by the layout and a
// single pane cannot be resized independently of its neighbours.
func (h *managerHandlers) paneResize(ctx context.Context, conn *Conn, payload json.RawMessage) (any, error) {
	var req PaneResizeRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.resize needs a sessionId"}
	}
	if req.Cols <= 0 || req.Rows <= 0 {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.resize needs a positive cols and rows"}
	}
	if err := checkViewport("pane.resize", req.Cols, req.Rows); err != nil {
		return nil, err
	}
	id := session.ID(req.SessionID)
	if err := h.mgr.Resize(ctx, id, clientKey(conn), req.Cols, req.Rows); err != nil {
		return nil, h.fail(ctx, err, id, session.PaneID(req.PaneID))
	}
	// This client now constrains the session, whether or not it attached with
	// a size. Record it so the viewport is given back on detach or on the
	// connection dropping; a size that is never released clamps the session to
	// a client that is no longer here.
	h.held.hold(conn, id)
	// Report what was actually applied. The layout may well have given the
	// pane less than the client's viewport.
	cols, rows := req.Cols, req.Rows
	if info, err := h.mgr.Get(ctx, id); err == nil {
		for _, p := range info.Panes {
			if req.PaneID == "" || string(p.ID) == req.PaneID {
				cols, rows = p.Cols, p.Rows
				break
			}
		}
	}
	return &PaneResizeResponse{Cols: cols, Rows: rows}, nil
}

func (h *managerHandlers) paneClose(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req PaneCloseRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" || req.PaneID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.close needs a sessionId and a paneId"}
	}
	id, pid := session.ID(req.SessionID), session.PaneID(req.PaneID)
	if err := h.mgr.ClosePane(ctx, id, pid); err != nil {
		return nil, h.fail(ctx, err, id, pid)
	}
	return &PaneCloseResponse{Closed: true}, nil
}

// paneFocus and paneZoom are the layout verbs. Both are thin: the Manager owns
// the tree, publishes [session.EventLayout] itself, and the handler must not
// recompute geometry here — two sources of truth about where a pane is drawn is
// the one bug this package's doc comment forbids.
func (h *managerHandlers) paneFocus(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req PaneFocusRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" || req.PaneID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.focus needs a sessionId and a paneId"}
	}
	id, pid := session.ID(req.SessionID), session.PaneID(req.PaneID)
	if err := h.mgr.Focus(ctx, id, pid); err != nil {
		return nil, h.fail(ctx, err, id, pid)
	}
	// Report what the session says, not what was asked for: a concurrent client
	// may have moved focus again, and a client that trusts its own request
	// paints a focus ring on a pane the daemon is not typing into.
	focused := req.PaneID
	if info, err := h.mgr.Get(ctx, id); err == nil && info.Focused != "" {
		focused = string(info.Focused)
	}
	return &PaneFocusResponse{Focused: focused}, nil
}

func (h *managerHandlers) paneZoom(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req PaneZoomRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" || req.PaneID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "pane.zoom needs a sessionId and a paneId"}
	}
	id, pid := session.ID(req.SessionID), session.PaneID(req.PaneID)
	if err := h.mgr.Zoom(ctx, id, pid, req.Zoom); err != nil {
		return nil, h.fail(ctx, err, id, pid)
	}
	return &PaneZoomResponse{Zoomed: req.Zoom}, nil
}

func (h *managerHandlers) splitRatio(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req SplitRatioRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" || req.SplitID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "split.ratio needs a sessionId and a splitId"}
	}
	if !(req.Ratio > 0 && req.Ratio < 1) {
		return nil, &Error{Code: CodeBadRequest, Message: "split.ratio needs a ratio between 0 and 1"}
	}
	rs, ok := h.mgr.(session.RatioSetter)
	if !ok {
		return nil, &Error{Code: CodeBadRequest, Message: "this daemon's session manager cannot resize a split"}
	}
	id := session.ID(req.SessionID)
	if err := rs.SetRatio(ctx, id, layout.ID(req.SplitID), req.Ratio); err != nil {
		return nil, h.fail(ctx, err, id, "")
	}
	return &SplitRatioResponse{}, nil
}

func (h *managerHandlers) sessionWorkspace(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req SessionWorkspaceRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "session.workspace needs a sessionId"}
	}
	ws, ok := h.mgr.(session.Workspacer)
	if !ok {
		return nil, &Error{Code: CodeUnimplemented, Message: "this daemon's session manager does not support workspaces"}
	}
	id := session.ID(req.SessionID)
	var (
		info session.Info
		err  error
		pid  session.PaneID
	)
	switch req.Op {
	case WorkspaceCreate:
		info, err = ws.CreateWorkspace(ctx, id, req.Name)
	case WorkspaceRename:
		if strings.TrimSpace(req.Target) == "" {
			return nil, &Error{Code: CodeBadRequest, Message: "session.workspace rename needs a target name"}
		}
		info, err = ws.RenameWorkspace(ctx, id, req.Name, req.Target)
	case WorkspaceSwitch:
		if strings.TrimSpace(req.Name) == "" {
			return nil, &Error{Code: CodeBadRequest, Message: "session.workspace switch needs a workspace name"}
		}
		info, err = ws.SwitchWorkspace(ctx, id, req.Name)
	case WorkspaceClose:
		info, err = ws.CloseWorkspace(ctx, id, req.Name)
	case WorkspaceMove:
		if strings.TrimSpace(req.Target) == "" {
			return nil, &Error{Code: CodeBadRequest, Message: "session.workspace move needs a target workspace"}
		}
		pid = session.PaneID(req.PaneID)
		info, err = ws.MovePaneToWorkspace(ctx, id, pid, req.Target)
	default:
		return nil, &Error{Code: CodeBadRequest, Message: fmt.Sprintf("unknown workspace op %q", string(req.Op))}
	}
	if err != nil {
		return nil, h.fail(ctx, err, id, pid)
	}
	return &SessionWorkspaceResponse{Session: sessionInfoProto(info)}, nil
}

func (h *managerHandlers) snapshotFetch(ctx context.Context, _ *Conn, payload json.RawMessage) (any, error) {
	var req SnapshotFetchRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" || req.PaneID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "snapshot.fetch needs a sessionId and a paneId"}
	}
	id, pid := session.ID(req.SessionID), session.PaneID(req.PaneID)
	enc, err := h.mgr.Snapshot(ctx, id, pid, req.ScrollbackLines)
	if err != nil {
		return nil, h.fail(ctx, err, id, pid)
	}
	return &SnapshotFetchResponse{PaneID: req.PaneID, Encoded: enc, Version: snapshotBlobVersion(enc)}, nil
}

// ---------------------------------------------------------------------------
// Attach, detach, and the event path
// ---------------------------------------------------------------------------

// attachment is one client's subscription to one session.
//
// It owns two goroutines. The reader drains the Manager's channel and does
// nothing that can block for long: it copies the event's bytes (Data is only
// valid until the handler returns — the Manager may reuse the buffer) and
// enqueues non-blockingly. The writer is the only goroutine that touches the
// socket, which is the only blocking step in the chain.
type attachment struct {
	id      string
	session session.ID
	conn    *Conn
	h       *managerHandlers

	out  chan *Frame
	done chan struct{}
	once sync.Once

	// pendingDrops is events dropped since the client was last told. The writer
	// flushes it as an [EventResync], on the next event or on a timer, so the
	// client always learns it must repaint from a snapshot.
	pendingDrops atomic.Uint64
	totalDrops   atomic.Uint64

	cancelSub func()
	// seqs is the per-pane output sequence counter. It is touched by the reader
	// goroutine only, so it needs no lock. A client uses a gap in it to decide
	// to re-fetch a snapshot instead of painting a hole.
	seqs map[session.PaneID]uint64
}

func (h *managerHandlers) attach(ctx context.Context, conn *Conn, payload json.RawMessage) (any, error) {
	var req AttachRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.SessionID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "attach needs a sessionId"}
	}
	id := session.ID(req.SessionID)

	// Subscribe FIRST, then read the session's state: the other order has a
	// window where a pane produces output that is in neither the snapshot the
	// client paints from nor the stream it listens to.
	//
	// ctx here is the CONNECTION's context, not the request's (see
	// Server.serveConn), which is exactly the lifetime an attachment wants:
	// the subscription dies when the client goes away or the daemon shuts down,
	// and in neither case does anything touch a pane.
	ch, cancel, err := h.mgr.Subscribe(ctx, id)
	if err != nil {
		return nil, h.fail(ctx, err, id, "")
	}
	info, err := h.mgr.Get(ctx, id)
	if err != nil {
		cancel()
		return nil, h.fail(ctx, err, id, "")
	}

	a := &attachment{
		id:        fmt.Sprintf("%s-a%d", conn.ID, h.srv.attachSeq.Add(1)),
		session:   id,
		conn:      conn,
		h:         h,
		out:       make(chan *Frame, h.queue),
		done:      make(chan struct{}),
		cancelSub: cancel,
	}
	conn.AddAttachment(a.id, string(id))
	h.srv.addAttachment(a)

	if verr := checkViewport("attach", req.Cols, req.Rows); verr != nil {
		// Same rule as a failed resize below: the attach goes ahead, at
		// somebody else's size, rather than letting one frame size a grid.
		h.log.Debug("hv daemon: attach viewport refused", "conn", conn.ID, "session", id, "err", verr)
	} else if req.Cols > 0 && req.Rows > 0 {
		if err := h.mgr.Resize(ctx, id, clientKey(conn), req.Cols, req.Rows); err != nil {
			// A viewport we could not register is not worth failing an attach
			// over: the client still sees the session, just at somebody else's
			// size. Saying so beats refusing to attach.
			h.log.Debug("hv daemon: attach could not set the client viewport",
				"conn", conn.ID, "session", id, "err", err)
		} else {
			h.held.hold(conn, id)
		}
	}

	go a.reader(ch)
	go a.writer()
	// Teardown watcher. A SIGKILLed client never sends a detach, so the
	// connection closing is the authoritative signal.
	go func() {
		select {
		case <-conn.Done():
		case <-ctx.Done():
		case <-a.done:
		}
		a.stop()
	}()

	return &AttachResponse{AttachID: a.id, Session: sessionInfoProto(info)}, nil
}

func (h *managerHandlers) detach(_ context.Context, conn *Conn, payload json.RawMessage) (any, error) {
	var req DetachRequest
	if err := decodeRequest(payload, &req); err != nil {
		return nil, err
	}
	if req.AttachID == "" {
		return nil, &Error{Code: CodeBadRequest, Message: "detach needs an attachId"}
	}
	a := h.srv.takeAttachment(req.AttachID)
	if a == nil {
		// Detaching twice, or detaching somebody else's attachment, is not an
		// error worth a code: the attachment is gone either way. Report it as
		// "nothing to do" and, critically, do not go near a pane.
		return &DetachResponse{Detached: conn.RemoveAttachment(req.AttachID)}, nil
	}
	if a.conn != conn {
		h.srv.addAttachment(a)
		return nil, &Error{Code: CodeBadRequest, Message: "that attachment belongs to another connection"}
	}
	a.stop()
	return &DetachResponse{Detached: true}, nil
}

// reader drains the Manager's event channel for this attachment's whole life.
//
// It must never block on anything slow. The Manager's own contract is that it
// drops events rather than apply backpressure to a pane's output pump; this
// side keeps that promise honest by doing the same thing one link later, so the
// Manager's channel is always being drained even while a client's socket is
// wedged.
func (a *attachment) reader(ch <-chan session.Event) {
	defer a.stop()
	for {
		select {
		case <-a.done:
			return
		case ev, ok := <-ch:
			if !ok {
				// The Manager closed the stream: the session is gone. Tell the
				// client in the vocabulary it already knows.
				a.enqueue(a.frame(EventSessionClosed, &SessionClosedEvent{SessionID: string(a.session)}))
				return
			}
			f, last := a.translate(ev)
			if f != nil {
				a.enqueue(f)
			}
			if last {
				return
			}
		}
	}
}

// translate turns a Manager event into a protocol frame, and reports whether it
// was the last event of the subscription.
func (a *attachment) translate(ev session.Event) (f *Frame, last bool) {
	sid := string(a.session)
	if ev.Session != "" {
		sid = string(ev.Session)
	}
	switch ev.Kind {
	case session.EventPaneOutput:
		// Data is only valid until we return from handling it — the Manager may
		// reuse the buffer — so it is copied before it is queued.
		return a.frame(EventPaneOutput, &PaneOutputEvent{
			SessionID: sid,
			PaneID:    string(ev.Pane),
			Data:      append([]byte(nil), ev.Data...),
			Seq:       a.nextSeq(ev.Pane),
		}), false
	case session.EventPaneExit:
		return a.frame(EventPaneExit, &PaneExitEvent{
			SessionID: sid, PaneID: string(ev.Pane), ExitErr: ev.ExitErr,
			ExitCode: ev.ExitCode,
		}), false
	case session.EventLayout:
		// Geometry changed. The event deliberately carries no geometry: this
		// runs on the Manager's event path, and calling back INTO the Manager
		// from here to fetch the new layout is a lock-order inversion waiting
		// to deadlock (a Manager may well emit while holding its own mutex).
		// The client re-reads the session instead, which is what
		// [session.EventLayout] already tells it to do.
		return a.frame(EventLayout, &LayoutEvent{SessionID: sid, PaneID: string(ev.Pane)}), false
	case session.EventSessionClosed:
		return a.frame(EventSessionClosed, &SessionClosedEvent{SessionID: sid}), true
	case session.EventResync:
		// The MANAGER dropped output before the daemon ever saw it (its own
		// fan-out refuses to apply backpressure to a pane's pump, exactly as
		// the Subscribe contract demands). That marker is the only thing that
		// tells a client its stream has a gap, so it must be forwarded, not
		// swallowed: a client that never hears it paints a hole forever. It
		// goes through the queue in order, so the client knows which side of
		// the gap the bytes after it are on.
		return a.frame(EventResync, &ResyncEvent{
			SessionID: sid,
			PaneID:    string(ev.Pane),
			AttachID:  a.id,
			Reason:    "the session dropped output for this pane; repaint from snapshot.fetch",
		}), false
	default:
		// An event kind this build does not know is dropped, not guessed at.
		a.h.log.Debug("hv daemon: unknown session event kind", "kind", string(ev.Kind))
		return nil, false
	}
}

func (a *attachment) frame(kind EventKind, payload any) *Frame {
	raw, err := MarshalPayload(payload)
	if err != nil {
		a.h.log.Debug("hv daemon: marshalling an event failed", "kind", string(kind), "err", err)
		return nil
	}
	return &Frame{Proto: ProtoVersion, Type: FrameEvent, Event: kind, Payload: raw}
}

// seqs is per-attachment and only ever touched by the reader goroutine.
func (a *attachment) nextSeq(p session.PaneID) uint64 {
	if a.seqs == nil {
		a.seqs = map[session.PaneID]uint64{}
	}
	a.seqs[p]++
	return a.seqs[p]
}

// enqueue hands a frame to the writer, or drops it. It NEVER blocks: the whole
// point of the bounded queue is that a client which has stopped reading its
// socket costs this attachment its events and nothing else.
func (a *attachment) enqueue(f *Frame) {
	if f == nil {
		return
	}
	select {
	case <-a.done:
	case a.out <- f:
	default:
		a.pendingDrops.Add(1)
		a.totalDrops.Add(1)
	}
}

// writer is the only goroutine that writes this attachment's events to the
// socket. [Conn.SendEvent] bounds the write with a deadline and disconnects a
// client that cannot keep up, so even this step cannot stall forever.
func (a *attachment) writer() {
	t := time.NewTicker(resyncFlush)
	defer t.Stop()
	for {
		select {
		case <-a.done:
			// The subscription has ended, but the last frames it produced —
			// pane.exit and session.closed, the two a client most needs — may
			// still be queued. Flush what is already there before leaving,
			// bounded by the queue's size and by each write's deadline, rather
			// than racing the client's last event away.
			a.drain()
			return
		case <-a.conn.Done():
			return
		case f := <-a.out:
			a.flushResync()
			if err := a.conn.writeFrame(f); err != nil {
				return
			}
		case <-t.C:
			// A drop with no event behind it must still reach the client: a
			// resync it never hears about is a hole it paints forever.
			a.flushResync()
		}
	}
}

// drain writes the frames already queued and returns. It takes at most
// cap(a.out)+1 frames so a producer that is still enqueueing cannot keep the
// writer here, and it stops at the first failed write (a dead socket).
func (a *attachment) drain() {
	a.flushResync()
	for i := 0; i <= cap(a.out); i++ {
		select {
		case f := <-a.out:
			if err := a.conn.writeFrame(f); err != nil {
				return
			}
		default:
			return
		}
	}
}

// flushResync tells the client it missed events and must repaint from a
// snapshot. It is sent outside the queue, so a full queue cannot swallow the
// one message that explains the full queue.
func (a *attachment) flushResync() {
	n := a.pendingDrops.Swap(0)
	if n == 0 {
		return
	}
	a.h.log.Debug("hv daemon: dropped events for a slow client",
		"conn", a.conn.ID, "attach", a.id, "dropped", n, "total", a.totalDrops.Load())
	if err := a.conn.SendEvent(EventResync, &ResyncEvent{
		SessionID: string(a.session),
		AttachID:  a.id,
		Dropped:   n,
		Reason:    "the daemon dropped events for this client; repaint from snapshot.fetch",
	}); err != nil {
		a.pendingDrops.Add(n)
	}
}

// stop ends the attachment. It unsubscribes, forgets this client's viewport and
// forgets the attachment — and it does NOT, under any circumstances, end a
// pane. Idempotent, and safe to call from any of the four places that can end
// an attachment (detach, connection close, server shutdown, session closed).
func (a *attachment) stop() {
	a.once.Do(func() {
		close(a.done)
		a.cancelSub()
		a.conn.RemoveAttachment(a.id)
		a.h.srv.takeAttachment(a.id)
		// Give the viewport back, or the session stays clamped to the size of
		// a client that is no longer here — unless this connection has another
		// attachment to the same session, in which case it still constrains
		// it. Nothing here ends a process.
		if !stillAttached(a.conn, a.session) {
			a.h.held.release(a.conn, a.session)
		}
	})
}

// ---------------------------------------------------------------------------
// Mapping
// ---------------------------------------------------------------------------

func sessionInfoProto(in session.Info) SessionInfo {
	out := SessionInfo{
		ID:        string(in.ID),
		Name:      in.Name,
		Workspace: in.Workspace,
		CreatedAt: in.Created,
		Attached:  in.Attached,
		Focused:   string(in.Focused),
		Zoomed:    new(string(in.Zoomed)),
		Origin:    in.Origin,
	}
	if len(in.Workspaces) > 0 {
		out.Workspaces = make([]WorkspaceInfo, len(in.Workspaces))
		for i, w := range in.Workspaces {
			out.Workspaces[i] = WorkspaceInfo{Name: w.Name, Panes: w.Panes}
		}
	}
	var nodes []layout.Info
	for _, p := range in.Panes {
		out.Panes = append(out.Panes, paneInfoProto(in.ID, p))
		nodes = append(nodes, p.Geometry)
	}
	if len(nodes) > 0 || len(in.Layout) > 0 {
		if raw, err := json.Marshal(&SessionLayout{Nodes: nodes, Tree: in.Layout}); err == nil {
			out.Layout = raw
		}
	}
	return out
}

func paneInfoProto(sid session.ID, p session.PaneInfo) PaneInfo {
	return PaneInfo{
		ID:        string(p.ID),
		SessionID: string(sid),
		Workspace: p.Workspace,
		Title:     p.Title,
		CWD:       p.Dir,
		PID:       p.Pid,
		Cols:      p.Cols,
		Rows:      p.Rows,
		Command:   p.Command,
		Exited:    p.Exited,
		ExitErr:   p.ExitErr,
		ExitCode:  p.ExitCode,
		ExitedAt:  p.ExitedAt,
	}
}

// splitOrient maps the protocol's two split names onto layout orientations.
// "h" splits left/right (two columns), as tmux's split-window -h does; "v"
// stacks (two rows). An empty direction is the zero Orient, which means "the
// Manager decides", not "columns".
func splitOrient(d SplitDirection) (layout.Orient, *Error) {
	switch d {
	case SplitNone:
		return 0, nil
	case SplitHorizontal:
		return layout.Columns, nil
	case SplitVertical:
		return layout.Rows, nil
	default:
		return 0, &Error{Code: CodeBadRequest, Message: fmt.Sprintf("unknown split direction %q", string(d))}
	}
}

// checkViewport refuses a client viewport larger than [pane.MaxDimension] in
// either direction. The Manager sizes a terminal emulator from these numbers,
// so a single request naming a 2147483647-column pane would otherwise be an
// out-of-memory kill of the daemon and every agent in it (issue #73, found by
// FuzzManagerHandlers). Zero and negative sizes are left to each verb's own
// rule, because "no size" means "use a default" for some of them.
func checkViewport(verb string, cols, rows int) *Error {
	if cols > pane.MaxDimension || rows > pane.MaxDimension {
		return &Error{Code: CodeBadRequest, Message: fmt.Sprintf("%s: a %dx%d viewport exceeds the %d-cell limit per side", verb, cols, rows, pane.MaxDimension)}
	}
	return nil
}

// clientKey is this connection's identity for the Manager's
// smallest-attached-viewport rule. A connection is a client: two terminals on
// one machine are two connections and must count separately, and the same
// connection attaching twice to one session is still one viewport.
func clientKey(c *Conn) string {
	if c == nil {
		return "conn:unknown"
	}
	return "conn:" + c.ID
}

func decodeRequest(payload json.RawMessage, v any) *Error {
	if err := UnmarshalPayload(payload, v); err != nil {
		return &Error{Code: CodeBadRequest, Message: err.Error()}
	}
	return nil
}

var errNoSuchPane = notFound{msg: "no such pane"}

// notFound is the daemon's own not-found error, used where the daemon itself
// decides a pane does not exist (Backend returning false).
type notFound struct{ msg string }

func (e notFound) Error() string   { return e.msg }
func (e notFound) NotFound() bool  { return true }
func (e notFound) Is(t error) bool { return t == fs.ErrNotExist }

// fail maps a Manager error onto a protocol error, reclassifying an opaque
// failure as [CodeNotFound] when the session or pane it names does not exist.
//
// The reclassification is the part that matters: "unknown session" MUST NOT
// reach a client as [CodeInternal], and a Manager written in another lane may
// signal it with nothing richer than an error string. So when the mapping would
// say "internal", the daemon asks the Manager whether the thing even exists
// before blaming itself. That costs one extra call on the failure path only,
// never on a keystroke.
func (h *managerHandlers) fail(ctx context.Context, err error, id session.ID, p session.PaneID) *Error {
	pe := protoError(err)
	if pe == nil {
		return nil
	}
	if pe.Code != CodeInternal || id == "" {
		return pe
	}
	// Use a context of our own: the caller's may be the one that just died.
	qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), managerQueryGrace)
	defer cancel()
	info, gerr := h.mgr.Get(qctx, id)
	if gerr != nil {
		return &Error{Code: CodeNotFound, Message: fmt.Sprintf("no such session %q", string(id))}
	}
	if p != "" {
		for _, have := range info.Panes {
			if have.ID == p {
				return pe
			}
		}
		return &Error{Code: CodeNotFound, Message: fmt.Sprintf("session %q has no pane %q", string(id), string(p))}
	}
	return pe
}

// protoError maps an error onto the protocol's code vocabulary. The vocabulary
// is proto.go's and is not extended here.
func protoError(err error) *Error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		return pe
	}
	var nf notFoundError
	if errors.As(err, &nf) && nf.NotFound() {
		return &Error{Code: CodeNotFound, Message: err.Error()}
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, layout.ErrNotFound) {
		return &Error{Code: CodeNotFound, Message: err.Error()}
	}
	var br badRequestError
	if errors.As(err, &br) && br.BadRequest() {
		return &Error{Code: CodeBadRequest, Message: err.Error()}
	}
	switch {
	case errors.Is(err, session.ErrNoWorkspace):
		return &Error{Code: CodeNoWorkspace, Message: err.Error()}
	case errors.Is(err, session.ErrWorkspaceNotEmpty):
		return &Error{Code: CodeWorkspaceNotEmpty, Message: err.Error()}
	case errors.Is(err, session.ErrLastWorkspace):
		return &Error{Code: CodeLastWorkspace, Message: err.Error()}
	case errors.Is(err, session.ErrWorkspaceExists):
		return &Error{Code: CodeWorkspaceExists, Message: err.Error()}
	case errors.Is(err, session.ErrWorkspaceName):
		return &Error{Code: CodeWorkspaceName, Message: err.Error()}
	case errors.Is(err, layout.ErrExists),
		errors.Is(err, layout.ErrNotLeaf),
		errors.Is(err, layout.ErrNotSplit),
		errors.Is(err, layout.ErrOrient),
		errors.Is(err, layout.ErrDir),
		errors.Is(err, layout.ErrID),
		errors.Is(err, layout.ErrNoRoom),
		errors.Is(err, layout.ErrNoBorder),
		errors.Is(err, layout.ErrEmpty):
		return &Error{Code: CodeBadRequest, Message: err.Error()}
	case errors.Is(err, pane.ErrSnapshotVersion),
		errors.Is(err, pane.ErrSnapshotCodec),
		errors.Is(err, pane.ErrSnapshotCorrupt):
		// A snapshot this build cannot speak is not the client's fault and not
		// a lie we should dress up as data.
		return &Error{Code: CodeInternal, Message: err.Error()}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The only thing that cancels a handler's context is the client going
		// away or the daemon stopping. Either way "shutting down" is the truth
		// a client can act on; "internal" would send it hunting a bug.
		return &Error{Code: CodeShuttingDown, Message: err.Error()}
	}
	// Last resort: a Manager that signals a missing session with nothing but a
	// message. fail() verifies this against the Manager before it is believed,
	// so a false positive here cannot invent a not-found.
	if looksMissing(err.Error()) {
		return &Error{Code: CodeNotFound, Message: err.Error()}
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

func looksMissing(msg string) bool {
	m := strings.ToLower(msg)
	for _, s := range []string{"no such", "not found", "unknown session", "unknown pane", "does not exist", "already gone"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// snapshotBlobVersion reads the version out of an encoded snapshot's header
// without decoding the body. The header is magic[6] + uint16 version, per
// pane.EncodeSnapshot; anything shorter is reported as 0 rather than guessed,
// because claiming this build's version for somebody else's bytes is how a
// client ends up decoding a format it cannot read.
func snapshotBlobVersion(b []byte) int {
	const headerLen = 10
	if len(b) < headerLen {
		return 0
	}
	return int(binary.LittleEndian.Uint16(b[6:8]))
}

// awaitCall runs fn with a bound. If ctx ends or the grace expires first it
// returns that reason and LEAVES fn running: fn is a call into a pane backend,
// and there is no way to cancel one. One parked goroutine is a better outcome
// than a connection that cannot be torn down.
func awaitCall(ctx context.Context, grace time.Duration, fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return &Error{
			Code:    CodePaneWriteTimeout,
			Message: fmt.Sprintf("pane write timed out: pane did not accept the write within %s; input may still arrive", grace),
		}
	}
}
