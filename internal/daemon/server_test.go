package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/pane"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// newTestServer starts a server on a private, per-test endpoint: a socket
// inside t.TempDir() on Unix, a uniquely-named pipe on Windows (see
// testendpoint_unix_test.go / testendpoint_windows_test.go). Nothing in this
// package ever touches a path outside t.TempDir(), and nothing touches the
// user's real control endpoint.
func newTestServer(t *testing.T, register func(*Server)) (*Server, Endpoint) {
	t.Helper()
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{
		Transport:        DefaultTransport(),
		Endpoint:         ep,
		Logger:           quietLogger(),
		Version:          "test",
		HandshakeTimeout: 2 * time.Second,
	})
	if register != nil {
		register(srv)
	}
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Serve did not return after shutdown")
		}
	})
	return srv, ep
}

func dialTest(t *testing.T, ep Endpoint) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: "test"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestHandshakeReportsKeepAwake(t *testing.T) {
	_, ep := newTestServer(t, func(s *Server) {
		s.opts.KeepAwake = func() KeepAwakeStatus {
			return KeepAwakeStatus{Mode: "agents", Held: true, Wanted: true, Line: "keep-awake: held"}
		}
	})
	status := dialTest(t, ep).Hello().KeepAwake
	if status == nil || !status.Held || !status.Wanted || status.Mode != "agents" || status.Line != "keep-awake: held" {
		t.Fatalf("keep-awake: %+v", status)
	}
}

func TestHandshakeAndPing(t *testing.T) {
	srv, ep := newTestServer(t, nil)
	srv.SessionCount = func() int { return 4 }
	c := dialTest(t, ep)

	if h := c.Hello(); h.Proto != ProtoVersion || h.ServerVersion != "test" || h.PID != os.Getpid() {
		t.Fatalf("hello = %+v", h)
	}
	pong, err := c.Ping(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pong.Sessions != 4 || pong.ServerTime.IsZero() {
		t.Fatalf("pong = %+v", pong)
	}
}

// TestControlEndpointIsPrivate is the security test, and it runs on both
// platforms: the permission bits of a unix socket and the DACL of a named pipe
// are the same promise expressed in two systems' vocabularies, so the assertion
// lives behind one helper and neither platform gets the weaker version of it.
func TestControlEndpointIsPrivate(t *testing.T) {
	_, ep := newTestServer(t, nil)
	assertEndpointIsPrivate(t, ep)
}

func TestProtoMismatchIsRefusedReadably(t *testing.T) {
	_, ep := newTestServer(t, nil)

	// Hand-rolled client: a real Client cannot send the wrong version.
	conn, err := DefaultTransport().Dial(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, _ := MarshalPayload(&HelloRequest{Proto: ProtoVersion + 99})
	if err := NewEncoder(conn).Encode(&Frame{Proto: ProtoVersion + 99, Type: FrameRequest, ID: "1", Verb: VerbHello, Payload: raw}); err != nil {
		t.Fatal(err)
	}
	f, err := NewDecoder(conn).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if f.OK || f.Error == nil || f.Error.Code != CodeProtoMismatch {
		t.Fatalf("frame = %+v", f)
	}
	if f.Error.Message == "" {
		t.Fatal("a version mismatch must carry a readable message")
	}
}

func TestHelloIsRequiredFirst(t *testing.T) {
	_, ep := newTestServer(t, nil)
	conn, err := DefaultTransport().Dial(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := NewEncoder(conn).Encode(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: "1", Verb: VerbPing}); err != nil {
		t.Fatal(err)
	}
	f, err := NewDecoder(conn).Decode()
	if err != nil {
		t.Fatal(err)
	}
	if f.OK || f.Error.Code != CodeNoHandshake {
		t.Fatalf("frame = %+v", f)
	}
}

func TestUnknownVerbAndUnimplementedVerb(t *testing.T) {
	_, ep := newTestServer(t, nil)
	c := dialTest(t, ep)

	// Unimplemented: defined in the table, no handler in this build. This is what
	// 2b/2c/2d see today for every pane verb.
	err := c.Call(context.Background(), VerbPaneWrite, &PaneWriteRequest{}, nil)
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeUnimplemented {
		t.Fatalf("err = %v", err)
	}

	// Unknown: not in the table at all. The client refuses it locally.
	if err := c.Call(context.Background(), Verb("pane.teleport"), nil, nil); err == nil {
		t.Fatal("expected a client-side rejection of an unknown verb")
	}

	// And the server refuses it too, for a client that is not ours.
	conn, err := DefaultTransport().Dial(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	enc, dec := NewEncoder(conn), NewDecoder(conn)
	hraw, _ := MarshalPayload(&HelloRequest{Proto: ProtoVersion})
	_ = enc.Encode(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: "1", Verb: VerbHello, Payload: hraw})
	if _, err := dec.Decode(); err != nil {
		t.Fatal(err)
	}
	_ = enc.Encode(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: "2", Verb: Verb("pane.teleport")})
	f, err := dec.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if f.OK || f.Error.Code != CodeUnknownVerb {
		t.Fatalf("frame = %+v", f)
	}
}

func TestHandlerErrorsAndPanics(t *testing.T) {
	_, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbSessionList, func(context.Context, *Conn, json.RawMessage) (any, error) {
			return nil, &Error{Code: CodeNotFound, Message: "nothing here"}
		})
		s.Handle(VerbPaneClose, func(context.Context, *Conn, json.RawMessage) (any, error) {
			return nil, errors.New("plain error")
		})
		s.Handle(VerbPaneResize, func(context.Context, *Conn, json.RawMessage) (any, error) {
			panic("boom")
		})
	})
	c := dialTest(t, ep)

	var pe *Error
	if err := c.Call(context.Background(), VerbSessionList, &SessionListRequest{}, nil); !errors.As(err, &pe) || pe.Code != CodeNotFound {
		t.Fatalf("typed error lost: %v", err)
	}
	if err := c.Call(context.Background(), VerbPaneClose, &PaneCloseRequest{}, nil); !errors.As(err, &pe) || pe.Code != CodeInternal {
		t.Fatalf("plain error = %v", err)
	}
	if err := c.Call(context.Background(), VerbPaneResize, &PaneResizeRequest{}, nil); !errors.As(err, &pe) || pe.Code != CodeInternal {
		t.Fatalf("panic error = %v", err)
	}
	// The daemon survived the panic.
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatalf("server died after a handler panic: %v", err)
	}
}

func TestSnapshotFetchOverTheWire(t *testing.T) {
	fake := pane.NewFake(8, 3)
	t.Cleanup(func() { _ = fake.Close() })
	fake.SetCell(0, 0, pane.Cell{Content: "世", Width: 2})
	fake.SetCell(2, 0, pane.Cell{Content: "!", Width: 1, Style: pane.Style{Attrs: pane.AttrBold}})
	fake.SetCursor(pane.Cursor{X: 3, Y: 0})

	_, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbSnapshotFetch, func(_ context.Context, _ *Conn, payload json.RawMessage) (any, error) {
			var req SnapshotFetchRequest
			if err := UnmarshalPayload(payload, &req); err != nil {
				return nil, &Error{Code: CodeBadRequest, Message: err.Error()}
			}
			snap, err := fake.Snapshot()
			if err != nil {
				return nil, err
			}
			enc, err := pane.EncodeSnapshot(snap)
			if err != nil {
				return nil, err
			}
			return &SnapshotFetchResponse{PaneID: req.PaneID, Encoded: enc, Version: int(pane.SnapshotVersion)}, nil
		})
	})
	c := dialTest(t, ep)

	resp, err := c.FetchSnapshot(context.Background(), SnapshotFetchRequest{SessionID: "s", PaneID: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.PaneID != "p" || resp.Version != int(pane.SnapshotVersion) {
		t.Fatalf("resp = %+v", resp)
	}
	got, err := pane.DecodeSnapshot(resp.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	if got.Cols != 8 || got.Rows != 3 || got.Cursor.X != 3 {
		t.Fatalf("snapshot = %+v", got)
	}
	cells := got.Grid[0].Cells(8)
	if cells[0].Content != "世" || cells[2].Content != "!" {
		t.Fatalf("grid row 0 = %+v", cells)
	}
}

func TestAttachDetachAndEvents(t *testing.T) {
	var attachSeq atomic.Uint64
	srv, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbAttach, func(_ context.Context, conn *Conn, payload json.RawMessage) (any, error) {
			var req AttachRequest
			if err := UnmarshalPayload(payload, &req); err != nil {
				return nil, &Error{Code: CodeBadRequest, Message: err.Error()}
			}
			id := "a" + string(rune('0'+attachSeq.Add(1)))
			conn.AddAttachment(id, req.SessionID)
			return &AttachResponse{AttachID: id, Session: SessionInfo{ID: req.SessionID}}, nil
		})
		s.Handle(VerbDetach, func(_ context.Context, conn *Conn, payload json.RawMessage) (any, error) {
			var req DetachRequest
			if err := UnmarshalPayload(payload, &req); err != nil {
				return nil, &Error{Code: CodeBadRequest, Message: err.Error()}
			}
			return &DetachResponse{Detached: conn.RemoveAttachment(req.AttachID)}, nil
		})
	})

	a := dialTest(t, ep)
	b := dialTest(t, ep)
	ra, err := a.Attach(context.Background(), AttachRequest{SessionID: "s1", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Attach(context.Background(), AttachRequest{SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	c := dialTest(t, ep) // attached to nothing

	// Both attached clients receive the same event; the third does not.
	srv.Broadcast("s1", EventPaneState, &PaneStateEvent{SessionID: "s1", PaneID: "p1", State: "needs_input", Reason: "AskUserQuestion"})
	for i, cl := range []*Client{a, b} {
		select {
		case ev := <-cl.Events():
			if ev.Kind != EventPaneState {
				t.Fatalf("client %d got %q", i, ev.Kind)
			}
			var pe PaneStateEvent
			if err := UnmarshalPayload(ev.Payload, &pe); err != nil {
				t.Fatal(err)
			}
			if pe.State != "needs_input" || pe.Reason != "AskUserQuestion" {
				t.Fatalf("client %d payload = %+v", i, pe)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("client %d received no event", i)
		}
	}
	select {
	case ev := <-c.Events():
		t.Fatalf("unattached client received %q", ev.Kind)
	case <-time.After(150 * time.Millisecond):
	}

	// Detach stops the stream.
	if err := a.Detach(context.Background(), ra.AttachID); err != nil {
		t.Fatal(err)
	}
	srv.Broadcast("s1", EventPaneExit, &PaneExitEvent{SessionID: "s1", PaneID: "p1"})
	select {
	case ev := <-a.Events():
		t.Fatalf("detached client still received %q", ev.Kind)
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case <-b.Events():
	case <-time.After(2 * time.Second):
		t.Fatal("still-attached client missed the event")
	}

	// An empty session ID is a broadcast to everyone.
	srv.Broadcast("", EventShuttingDown, &ShuttingDownEvent{Reason: "x"})
	for i, cl := range []*Client{a, b, c} {
		select {
		case <-cl.Events():
		case <-time.After(2 * time.Second):
			t.Fatalf("client %d missed the global broadcast", i)
		}
	}
}

func TestConcurrentClients(t *testing.T) {
	var served atomic.Int64
	_, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbSessionList, func(ctx context.Context, _ *Conn, _ json.RawMessage) (any, error) {
			served.Add(1)
			return &SessionListResponse{Sessions: []SessionInfo{{ID: "s1"}}}, nil
		})
	})

	const clients, calls = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, clients*calls)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cl, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: "stress"})
			if err != nil {
				errs <- err
				return
			}
			defer cl.Close()
			var inner sync.WaitGroup
			for j := 0; j < calls; j++ {
				inner.Add(1)
				go func() {
					defer inner.Done()
					ss, err := cl.ListSessions(ctx)
					if err != nil {
						errs <- err
						return
					}
					if len(ss) != 1 || ss[0].ID != "s1" {
						errs <- errors.New("wrong response routed to this call")
					}
				}()
			}
			inner.Wait()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent call failed: %v", err)
	}
	if got := served.Load(); got != clients*calls {
		t.Fatalf("handler ran %d times, want %d", got, clients*calls)
	}
}

func TestContextCancellationAbandonsACall(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var sawCancel atomic.Bool
	_, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbSessionList, func(ctx context.Context, _ *Conn, _ json.RawMessage) (any, error) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				sawCancel.Store(true)
			}
			return &SessionListResponse{}, nil
		})
	})
	c := dialTest(t, ep)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- c.Call(ctx, VerbSessionList, &SessionListRequest{}, nil) }()
	<-entered
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Call did not return after its context was cancelled")
	}
	close(release)

	// The connection is still usable: responses route by ID, not by position.
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatalf("connection unusable after an abandoned call: %v", err)
	}
}

func TestHandlerContextDiesWithItsConnection(t *testing.T) {
	entered := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	_, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbSessionList, func(ctx context.Context, _ *Conn, _ json.RawMessage) (any, error) {
			entered <- struct{}{}
			<-ctx.Done()
			cancelled <- struct{}{}
			return &SessionListResponse{}, nil
		})
	})
	c := dialTest(t, ep)
	go func() { _ = c.Call(context.Background(), VerbSessionList, &SessionListRequest{}, nil) }()
	<-entered
	_ = c.Close()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("handler context was not cancelled when its client vanished")
	}
}

func TestGracefulShutdown(t *testing.T) {
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{Endpoint: ep, Logger: quietLogger(), Version: "test"})
	srv.SessionCount = func() int { return 0 }
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background()) }()

	c := dialTest(t, ep)
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}

	sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer scancel()
	if err := srv.Shutdown(sctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return")
	}

	// The client was told, and the connection ended.
	saw := false
	for ev := range c.Events() {
		if ev.Kind == EventShuttingDown {
			saw = true
		}
	}
	if !saw {
		t.Error("attached client was not told the daemon was going away")
	}
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client connection stayed open")
	}

	// The endpoint is gone, and a second Shutdown is a no-op.
	assertEndpointIsGone(t, ep)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown = %v", err)
	}
	if _, err := Dial(context.Background(), ClientOptions{Endpoint: ep}); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("dial after shutdown = %v, want ErrNotRunning", err)
	}
}

func TestShutdownVerb(t *testing.T) {
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{Endpoint: ep, Logger: quietLogger()})
	var sessions atomic.Int64
	sessions.Store(1)
	srv.SessionCount = func() int { return int(sessions.Load()) }
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	c := dialTest(t, ep)
	// Refused while sessions are alive: a stray shutdown must not kill agents.
	err := c.Shutdown(context.Background(), false)
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeBadRequest {
		t.Fatalf("non-forced shutdown err = %v", err)
	}
	sessions.Store(0)
	if err := c.Shutdown(context.Background(), false); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop after a shutdown request")
	}
}

func TestServeStopsOnContextCancel(t *testing.T) {
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{Endpoint: ep, Logger: quietLogger()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	// Wait for the bind. Dialability, not a filesystem entry, is what "bound"
	// means on both platforms.
	waitDialable(t, ep)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return on context cancellation")
	}
}

func TestHandshakeTimeoutDropsASilentConnection(t *testing.T) {
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{Endpoint: ep, Logger: quietLogger(), HandshakeTimeout: 100 * time.Millisecond})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	conn, err := DefaultTransport().Dial(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("expected the silent connection to be dropped")
	}
}

func TestHandleRejectsBadRegistration(t *testing.T) {
	t.Parallel()
	srv := NewServer(ServerOptions{Logger: quietLogger()})
	noop := func(context.Context, *Conn, json.RawMessage) (any, error) { return nil, nil }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Handle on an unknown verb should panic")
			}
		}()
		srv.Handle(Verb("nope"), noop)
	}()
	srv.Handle(VerbSessionList, noop)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a double registration should panic")
			}
		}()
		srv.Handle(VerbSessionList, noop)
	}()
	// Replace is the explicit override.
	srv.Replace(VerbSessionList, noop)
}

func TestConnHelloAndAttachments(t *testing.T) {
	seen := make(chan *Conn, 1)
	_, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbSessionList, func(_ context.Context, conn *Conn, _ json.RawMessage) (any, error) {
			seen <- conn
			return &SessionListResponse{}, nil
		})
	})
	ctx := context.Background()
	c, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: "named", Version: "9.9"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ListSessions(ctx); err != nil {
		t.Fatal(err)
	}
	conn := <-seen
	h := conn.Hello()
	if h == nil || h.ClientName != "named" || h.ClientVersion != "9.9" {
		t.Fatalf("hello = %+v", h)
	}
	conn.AddAttachment("a1", "s1")
	if got := conn.Attachments(); len(got) != 1 || got["a1"] != "s1" {
		t.Fatalf("attachments = %+v", got)
	}
	if !conn.RemoveAttachment("a1") {
		t.Fatal("RemoveAttachment reported a miss for a live attachment")
	}
	if conn.RemoveAttachment("a1") {
		t.Fatal("RemoveAttachment reported a hit twice")
	}

	_ = c.Close()
	select {
	case <-conn.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Conn.Done was not closed when the client left")
	}
}

func TestEventOverflowIsCountedNotBlocking(t *testing.T) {
	srv, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbAttach, func(_ context.Context, conn *Conn, _ json.RawMessage) (any, error) {
			conn.AddAttachment("a", "s")
			return &AttachResponse{AttachID: "a", Session: SessionInfo{ID: "s"}}, nil
		})
	})
	ctx := context.Background()
	c, err := Dial(ctx, ClientOptions{Endpoint: ep, EventBuffer: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Attach(ctx, AttachRequest{SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		srv.Broadcast("s", EventPaneExit, &PaneExitEvent{SessionID: "s", PaneID: "p"})
	}
	deadline := time.Now().Add(3 * time.Second)
	for c.Dropped() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.Dropped() == 0 {
		t.Fatal("expected events to be dropped rather than block the read loop")
	}
	// Requests still work, which is the point of dropping.
	if _, err := c.Ping(ctx); err != nil {
		t.Fatalf("ping after an event overflow: %v", err)
	}
}

func TestClientCallAfterClose(t *testing.T) {
	_, ep := newTestServer(t, nil)
	c := dialTest(t, ep)
	_ = c.Close()
	if _, err := c.Ping(context.Background()); err == nil {
		t.Fatal("expected an error calling on a closed client")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
}

func TestServerOutlivesAKilledClient(t *testing.T) {
	// The premise of the whole daemon: a client disappearing mid-call must not
	// disturb the server or other clients.
	_, ep := newTestServer(t, func(s *Server) {
		s.Handle(VerbSessionList, func(context.Context, *Conn, json.RawMessage) (any, error) {
			return &SessionListResponse{}, nil
		})
	})
	survivor := dialTest(t, ep)

	for i := 0; i < 5; i++ {
		conn, err := DefaultTransport().Dial(context.Background(), ep)
		if err != nil {
			t.Fatal(err)
		}
		hraw, _ := MarshalPayload(&HelloRequest{Proto: ProtoVersion})
		_ = NewEncoder(conn).Encode(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: "1", Verb: VerbHello, Payload: hraw})
		// Rip the socket away without reading the reply.
		_ = conn.Close()
	}
	if _, err := survivor.ListSessions(context.Background()); err != nil {
		t.Fatalf("survivor call failed: %v", err)
	}
}
