package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/layout"
	"github.com/Dukotah/hv/internal/hv/session"
)

// refHandlers is a reference set of daemon verb handlers over a
// [session.Manager]. It is the other half of the reference stack (see
// refmanager_test.go) and documents four things the shipping handler lane has to
// get right, because each one is a way to pass every unit test and still ship a
// broken multiplexer:
//
//  1. pane.write with Bracketed=true goes to the BACKEND's Paste, never to
//     Manager.Write. Wrapping the data in ESC[200~/ESC[201~ and writing it is the
//     prompt injection the pane package's sanitiser exists to stop, and it is
//     also how a multi-line paste starts submitting line by line.
//  2. attach takes a subscription per attachment and pumps it from its OWN
//     goroutine. One goroutine per attachment is what keeps a wedged client from
//     stalling the others: the Manager drops that subscriber's events and
//     nothing upstream of it ever blocks.
//  3. detach, and a dropped connection, release the attachment and the
//     subscription, and NOTHING ELSE. No pane is touched.
//  4. detach expresses "this client is gone" to the Manager as
//     Resize(id, attachID, 0, 0), so the session's size stops being clamped by a
//     client that left.
//  5. a dropped event reaches the client as [daemon.EventResync]. The Manager
//     may drop a slow subscriber's events — it must, or the PTY waits on a
//     socket — but the client has to learn it so it can repaint from
//     snapshot.fetch. A pump that ignores session.EventResync turns a bounded,
//     visible gap into a permanently wrong screen, which is worse than a stall.
type refHandlers struct {
	m session.Manager

	mu      sync.Mutex
	attach  map[string]func() // attachID -> subscription cancel
	seq     atomic.Uint64
	srvName string
}

func registerRefHandlers(srv *daemon.Server, m session.Manager) error {
	h := &refHandlers{m: m, attach: map[string]func(){}, srvName: "e2e-reference"}
	srv.Replace(daemon.VerbSessionCreate, h.sessionCreate)
	srv.Replace(daemon.VerbSessionList, h.sessionList)
	srv.Replace(daemon.VerbSessionKill, h.sessionKill)
	srv.Replace(daemon.VerbPaneCreate, h.paneCreate)
	srv.Replace(daemon.VerbPaneWrite, h.paneWrite)
	srv.Replace(daemon.VerbPaneResize, h.paneResize)
	srv.Replace(daemon.VerbPaneClose, h.paneClose)
	srv.Replace(daemon.VerbAttach, h.attachVerb)
	srv.Replace(daemon.VerbDetach, h.detachVerb)
	srv.Replace(daemon.VerbSnapshotFetch, h.snapshotFetch)
	srv.SessionCount = func() int {
		got, err := m.List(context.Background())
		if err != nil {
			return 0
		}
		return len(got)
	}
	return nil
}

func badRequest(err error) error {
	return &daemon.Error{Code: daemon.CodeBadRequest, Message: err.Error()}
}

func notFound(err error) error {
	return &daemon.Error{Code: daemon.CodeNotFound, Message: err.Error()}
}

// exitCodeOf digs a numeric status out of an exit error string.
//
// This exists because of a seam mismatch worth naming: the wire's
// [daemon.PaneExitEvent] carries an ExitCode int, while [session.Event] and
// [session.PaneInfo] carry only ExitErr as a string. Something has to convert,
// and a handler parsing "exit status 7" is the worst place for it — the shipping
// lane should carry the code on the session event instead.
func exitCodeOf(msg string) int {
	const prefix = "exit status "
	i := strings.Index(msg, prefix)
	if i < 0 {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(msg[i+len(prefix):]))
	if err != nil {
		return 0
	}
	return n
}

func protoPane(sid session.ID, pi session.PaneInfo) daemon.PaneInfo {
	return daemon.PaneInfo{
		ID:        string(pi.ID),
		SessionID: string(sid),
		Title:     pi.Title,
		PID:       pi.Pid,
		Cols:      pi.Cols,
		Rows:      pi.Rows,
		Exited:    pi.Exited,
		ExitCode:  exitCodeOf(pi.ExitErr),
	}
}

func protoSession(info session.Info) daemon.SessionInfo {
	out := daemon.SessionInfo{
		ID:        string(info.ID),
		Name:      info.Name,
		CreatedAt: info.Created,
		Attached:  info.Attached,
	}
	for _, pi := range info.Panes {
		out.Panes = append(out.Panes, protoPane(info.ID, pi))
	}
	return out
}

func (h *refHandlers) sessionCreate(ctx context.Context, _ *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.SessionCreateRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	spec := session.CreateSpec{Name: req.Name, Cols: req.Cols, Rows: req.Rows}
	if len(req.Command) > 0 {
		spec.First = &session.PaneSpec{
			Command: req.Command,
			Dir:     req.CWD,
			Env:     req.Env,
			Split:   layout.Columns,
		}
	}
	info, err := h.m.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &daemon.SessionCreateResponse{Session: protoSession(info)}, nil
}

func (h *refHandlers) sessionList(ctx context.Context, _ *daemon.Conn, _ json.RawMessage) (any, error) {
	got, err := h.m.List(ctx)
	if err != nil {
		return nil, err
	}
	res := &daemon.SessionListResponse{}
	for _, info := range got {
		res.Sessions = append(res.Sessions, protoSession(info))
	}
	return res, nil
}

func (h *refHandlers) sessionKill(ctx context.Context, _ *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.SessionKillRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	if err := h.m.Kill(ctx, session.ID(req.ID)); err != nil {
		return nil, notFound(err)
	}
	return &daemon.SessionKillResponse{ID: req.ID, Killed: true}, nil
}

func (h *refHandlers) paneCreate(ctx context.Context, _ *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.PaneCreateRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	o := layout.Columns
	if req.Direction == daemon.SplitVertical {
		o = layout.Rows
	}
	pi, err := h.m.NewPane(ctx, session.ID(req.SessionID), session.PaneSpec{
		Command: req.Command,
		Dir:     req.CWD,
		Env:     req.Env,
		Target:  session.PaneID(req.SplitFrom),
		Split:   o,
	})
	if err != nil {
		return nil, err
	}
	return &daemon.PaneCreateResponse{Pane: protoPane(session.ID(req.SessionID), pi)}, nil
}

// paneWrite is point 1 of this file's doc comment: the bracketed branch is the
// paste gate's protocol half.
func (h *refHandlers) paneWrite(ctx context.Context, _ *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.PaneWriteRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	sid, pid := session.ID(req.SessionID), session.PaneID(req.PaneID)
	if req.Bracketed {
		b, ok := h.m.Backend(sid, pid)
		if !ok {
			return nil, notFound(fmt.Errorf("no pane %q in session %q", pid, sid))
		}
		// Paste, NOT Write. The backend decides whether the program wants the
		// markers, and the backend strips an embedded end marker out of the
		// payload. Writing pre-wrapped bytes here would bypass both.
		if err := b.Paste(req.Data); err != nil {
			return nil, err
		}
		return &daemon.PaneWriteResponse{N: len(req.Data)}, nil
	}
	if err := h.m.Write(ctx, sid, pid, req.Data); err != nil {
		return nil, err
	}
	return &daemon.PaneWriteResponse{N: len(req.Data)}, nil
}

// paneResize treats a pane resize as "this client's viewport changed".
//
// session.Manager has no per-pane resize: pane sizes come from the layout, and
// the only thing a client may set is its own viewport. A handler that invented a
// per-pane size would be the second source of truth the session package exists
// to prevent. The response reports the size the pane actually ended up at, which
// is what [daemon.PaneResizeResponse] already promises may differ from the
// request.
func (h *refHandlers) paneResize(ctx context.Context, conn *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.PaneResizeRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	sid := session.ID(req.SessionID)
	client := conn.ID
	for id, s := range conn.Attachments() {
		if s == req.SessionID {
			client = id
			break
		}
	}
	if err := h.m.Resize(ctx, sid, client, req.Cols, req.Rows); err != nil {
		return nil, err
	}
	info, err := h.m.Get(ctx, sid)
	if err != nil {
		return nil, err
	}
	for _, pi := range info.Panes {
		if string(pi.ID) == req.PaneID {
			return &daemon.PaneResizeResponse{Cols: pi.Cols, Rows: pi.Rows}, nil
		}
	}
	return nil, notFound(fmt.Errorf("no pane %q", req.PaneID))
}

func (h *refHandlers) paneClose(ctx context.Context, _ *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.PaneCloseRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	if err := h.m.ClosePane(ctx, session.ID(req.SessionID), session.PaneID(req.PaneID)); err != nil {
		return nil, notFound(err)
	}
	return &daemon.PaneCloseResponse{Closed: true}, nil
}

func (h *refHandlers) attachVerb(ctx context.Context, conn *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.AttachRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	sid := session.ID(req.SessionID)
	if _, err := h.m.Get(ctx, sid); err != nil {
		return nil, notFound(err)
	}
	attachID := fmt.Sprintf("a%d", h.seq.Add(1))

	// Subscribe on a background context, not on the handler's: the subscription
	// outlives this call and is released by detach, by Conn.Done, or by the
	// cancel below. Tying it to the handler context would end the stream the
	// instant attach returned.
	evs, cancel, err := h.m.Subscribe(context.Background(), sid)
	if err != nil {
		return nil, err
	}
	conn.AddAttachment(attachID, req.SessionID)
	if req.Cols > 0 && req.Rows > 0 {
		if err := h.m.Resize(ctx, sid, attachID, req.Cols, req.Rows); err != nil {
			cancel()
			return nil, err
		}
	}
	h.mu.Lock()
	h.attach[attachID] = cancel
	h.mu.Unlock()

	// Point 2: one pump goroutine per attachment, and it is the only thing that
	// can be slowed down by this client.
	go h.pump(conn, attachID, sid, evs)

	info, err := h.m.Get(ctx, sid)
	if err != nil {
		return nil, err
	}
	return &daemon.AttachResponse{AttachID: attachID, Session: protoSession(info)}, nil
}

func (h *refHandlers) pump(conn *daemon.Conn, attachID string, sid session.ID, evs <-chan session.Event) {
	defer h.release(attachID, sid, conn)
	var seq uint64
	for {
		select {
		case <-conn.Done():
			return
		case ev, ok := <-evs:
			if !ok {
				return
			}
			switch ev.Kind {
			case session.EventPaneOutput:
				seq++
				_ = conn.SendEvent(daemon.EventPaneOutput, &daemon.PaneOutputEvent{
					SessionID: string(ev.Session), PaneID: string(ev.Pane), Seq: seq,
				})
			case session.EventPaneExit:
				_ = conn.SendEvent(daemon.EventPaneExit, &daemon.PaneExitEvent{
					SessionID: string(ev.Session), PaneID: string(ev.Pane),
					ExitCode: exitCodeOf(ev.ExitErr),
				})
			case session.EventSessionClosed:
				_ = conn.SendEvent(daemon.EventSessionClosed, &daemon.SessionClosedEvent{
					SessionID: string(ev.Session),
				})
				return
			case session.EventResync:
				// Half of the no-backpressure contract: this subscriber lost
				// events, so the client is told to repaint from snapshot.fetch
				// rather than left painting a grid it believes is current. A
				// pump that swallows this is how a lossy fan-out becomes a
				// silently wrong screen.
				_ = conn.SendEvent(daemon.EventResync, &daemon.ResyncEvent{
					SessionID: string(ev.Session), AttachID: attachID,
					Reason: "the session dropped events for this subscriber",
				})
			case session.EventLayout:
				// [daemon.EventLayout] carries no geometry on purpose: a client
				// repaints from the session's state. Forwarding it is not
				// optional — a client whose panes just moved and was not told
				// draws the old tiling over the new one until something else
				// happens to wake it up.
				_ = conn.SendEvent(daemon.EventLayout, &daemon.LayoutEvent{
					SessionID: string(ev.Session), PaneID: string(ev.Pane),
				})
			}
		}
	}
}

// release is point 3: it ends the attachment and the subscription, and touches
// no pane. It also tells the Manager this client's viewport is gone (point 4).
func (h *refHandlers) release(attachID string, sid session.ID, conn *daemon.Conn) {
	h.mu.Lock()
	cancel := h.attach[attachID]
	delete(h.attach, attachID)
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	conn.RemoveAttachment(attachID)
	_ = h.m.Resize(context.Background(), sid, attachID, 0, 0)
}

func (h *refHandlers) detachVerb(_ context.Context, conn *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.DetachRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	sid := session.ID(conn.Attachments()[req.AttachID])
	h.mu.Lock()
	_, known := h.attach[req.AttachID]
	h.mu.Unlock()
	if !known {
		return &daemon.DetachResponse{Detached: false}, nil
	}
	h.release(req.AttachID, sid, conn)
	return &daemon.DetachResponse{Detached: true}, nil
}

func (h *refHandlers) snapshotFetch(ctx context.Context, _ *daemon.Conn, raw json.RawMessage) (any, error) {
	var req daemon.SnapshotFetchRequest
	if err := daemon.UnmarshalPayload(raw, &req); err != nil {
		return nil, badRequest(err)
	}
	enc, err := h.m.Snapshot(ctx, session.ID(req.SessionID), session.PaneID(req.PaneID), req.ScrollbackLines)
	if err != nil {
		return nil, notFound(err)
	}
	return &daemon.SnapshotFetchResponse{
		PaneID: req.PaneID, Encoded: enc, Version: int(decodeVersion(enc)),
	}, nil
}
