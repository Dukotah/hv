package remote

// A fake daemon, spoken straight onto the wire.
//
// The ordering rules this package exists to get right are rules about WHEN a
// frame arrives relative to another frame: a snapshot response overtaking the
// output events it already contains, a Seq gap, a resync marker, a socket that
// dies mid-call. A real daemon.Server assigns its own sequence numbers from its
// own goroutines and will not reproduce any of that on demand, so the ordering
// tests drive the Manager from the other end of the socket, where the test
// decides the order. live_test.go is the counterweight: a real server, a real
// Mux and a real pane, proving the package works against the thing that ships.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/testsock"
)

// fakeDaemon serves exactly one connection and answers verbs from handlers the
// test installs.
type fakeDaemon struct {
	t  *testing.T
	ln net.Listener
	ep daemon.Endpoint

	mu        sync.Mutex
	conn      net.Conn
	enc       *daemon.Encoder
	handlers  map[daemon.Verb]func(payload json.RawMessage) (any, *daemon.Error)
	ready     chan struct{}
	readyOnce sync.Once
	calls     map[daemon.Verb]int
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	ep := testEndpoint(t)
	// The REAL transport, not net.Listen("unix", ...): a unix socket is not an
	// endpoint on Windows, and hardcoding one here is why this whole file only
	// ever ran on Linux.
	ln, err := daemon.DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeDaemon{
		t:        t,
		ln:       ln,
		ep:       ep,
		handlers: map[daemon.Verb]func(json.RawMessage) (any, *daemon.Error){},
		ready:    make(chan struct{}),
		calls:    map[daemon.Verb]int{},
	}
	t.Cleanup(func() { _ = ln.Close() })
	// Several accept goroutines, for the same reason daemon.Server runs several
	// (see acceptWorkers there): on Windows a client's owner check opens the
	// pipe and occupies the only pending instance, so a fake with one Accept in
	// flight starves the dial that follows.
	for i := 0; i < 2; i++ {
		go f.accept()
	}
	return f
}

// handle installs a handler. Handlers run on the connection's read goroutine,
// so a handler that blocks blocks the daemon's answers — which is exactly how
// the "snapshot response is late" test is written.
func (f *fakeDaemon) handle(v daemon.Verb, fn func(json.RawMessage) (any, *daemon.Error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[v] = fn
}

func (f *fakeDaemon) callCount(v daemon.Verb) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[v]
}

// accept serves connections until the listener closes.
//
// It is a LOOP, not a single Accept, and that is a Windows requirement rather
// than tidiness. A client there reads the pipe's owner before trusting it, and
// reading a pipe's security information by name has to open the pipe — which
// consumes a pending instance. A fake that accepted exactly once had its only
// instance eaten by that query, and the client's real dial then found nothing
// listening. Every mirror test in this package failed that way on Windows while
// passing on Linux, where the check does not exist.
//
// A connection that sends no frames (the owner query) simply reaches EOF and
// the loop comes round again.
func (f *fakeDaemon) accept() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		// A connection per goroutine. serve blocks until its connection ends,
		// and a client's owner check can open the pipe SEVERAL times while
		// retrying — so serving inline let those phantom opens occupy every
		// accept goroutine and the real dial then waited for a hello nobody
		// was left to answer. The real daemon has always done it this way.
		go f.serve(conn)
	}
}

// serve answers one connection.
//
// The connection is only adopted as THE client — the one f.output and the other
// event pushers write to — once it has actually spoken the protocol. That
// distinction is the whole correctness of this fake on Windows: a client there
// opens the pipe once to read its owner before it dials, so the fake sees
// connections that never send a frame and then vanish. Adopting on accept meant
// a phantom could overwrite the live client's encoder, after which every pushed
// event went to a closed connection and the test waited for a repaint that
// could never arrive. That is what turned these tests from "fails fast with
// busy" into "hangs for 40 seconds and then fails", which is a much better
// disguise.
func (f *fakeDaemon) serve(conn net.Conn) {
	dec := daemon.NewDecoder(conn)
	adopted := false
	for {
		fr, err := dec.Decode()
		if err != nil {
			return
		}
		if fr.Type != daemon.FrameRequest {
			continue
		}
		if !adopted {
			adopted = true
			f.mu.Lock()
			f.conn = conn
			f.enc = daemon.NewEncoder(conn)
			f.mu.Unlock()
			f.readyOnce.Do(func() { close(f.ready) })
		}
		f.mu.Lock()
		f.calls[fr.Verb]++
		h := f.handlers[fr.Verb]
		enc := f.enc
		f.mu.Unlock()

		var (
			out  any
			derr *daemon.Error
		)
		switch {
		case fr.Verb == daemon.VerbHello:
			out = &daemon.HelloResponse{Proto: daemon.ProtoVersion, ServerVersion: "fake"}
		case h != nil:
			out, derr = h(fr.Payload)
		default:
			derr = &daemon.Error{Code: daemon.CodeUnimplemented, Message: "the fake daemon has no handler for " + string(fr.Verb)}
		}
		res := &daemon.Frame{Proto: daemon.ProtoVersion, Type: daemon.FrameResponse, ID: fr.ID}
		if derr != nil {
			res.Error = derr
		} else {
			res.OK = true
			raw, err := daemon.MarshalPayload(out)
			if err != nil {
				res.OK = false
				res.Error = &daemon.Error{Code: daemon.CodeInternal, Message: err.Error()}
			}
			res.Payload = raw
		}
		if err := enc.Encode(res); err != nil && !errors.Is(err, net.ErrClosed) {
			return
		}
	}
}

// push sends one event frame.
func (f *fakeDaemon) push(kind daemon.EventKind, payload any) {
	<-f.ready
	raw, err := daemon.MarshalPayload(payload)
	if err != nil {
		f.t.Fatalf("marshal event: %v", err)
	}
	f.mu.Lock()
	enc := f.enc
	f.mu.Unlock()
	if enc == nil {
		return
	}
	if err := enc.Encode(&daemon.Frame{
		Proto: daemon.ProtoVersion, Type: daemon.FrameEvent, Event: kind, Payload: raw,
	}); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
		f.t.Errorf("push %s: %v", kind, err)
	}
}

func (f *fakeDaemon) output(sid, pid string, seq uint64, data string) {
	f.push(daemon.EventPaneOutput, &daemon.PaneOutputEvent{
		SessionID: sid, PaneID: pid, Seq: seq, Data: []byte(data),
	})
}

// hangUp kills the socket the way a crashed daemon or a dropped SSH link does:
// no detach, no shutdown event, just gone.
func (f *fakeDaemon) hangUp() {
	<-f.ready
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	_ = f.ln.Close()
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

const (
	testSession = "s1"
	testPane    = "p1"
)

// fakeState is the session the fake daemon reports, and the authoritative grid
// a snapshot fetch answers from. The test writes bytes into authoritative
// exactly as the real pane's emulator would have, so "the mirror matches the
// authoritative snapshot" is a real comparison and not a tautology.
type fakeState struct {
	mu            sync.Mutex
	authoritative *pane.VT
	cols, rows    int
	exited        bool
	exitErr       string
}

func (s *fakeState) write(b string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.authoritative.Write([]byte(b))
}

func (s *fakeState) render() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authoritative.Render()
}

func (s *fakeState) encode() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.authoritative.Snapshot()
	if err != nil {
		panic(err)
	}
	out, err := pane.EncodeSnapshot(snap)
	if err != nil {
		panic(err)
	}
	return out
}

func (s *fakeState) sessionInfo() daemon.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	layoutRaw, err := json.Marshal(&daemon.SessionLayout{
		Nodes: []layout.Info{{ID: testPane, Leaf: true}},
	})
	if err != nil {
		panic(err)
	}
	return daemon.SessionInfo{
		ID:      testSession,
		Name:    "fake",
		Focused: testPane,
		Layout:  layoutRaw,
		Panes: []daemon.PaneInfo{{
			ID: testPane, SessionID: testSession, Cols: s.cols, Rows: s.rows,
			Title: "fake pane", PID: 4242, Exited: s.exited, ExitErr: s.exitErr,
			Command: []string{"agent"},
		}},
	}
}

type fixture struct {
	f   *fakeDaemon
	m   *Manager
	st  *fakeState
	cli *daemon.Client
}

func newFixture(t *testing.T, cols, rows int) *fixture {
	t.Helper()
	f := newFakeDaemon(t)
	st := &fakeState{authoritative: pane.NewVT(cols, rows, 100), cols: cols, rows: rows}

	f.handle(daemon.VerbSessionList, func(json.RawMessage) (any, *daemon.Error) {
		return &daemon.SessionListResponse{Sessions: []daemon.SessionInfo{st.sessionInfo()}}, nil
	})
	f.handle(daemon.VerbAttach, func(json.RawMessage) (any, *daemon.Error) {
		return &daemon.AttachResponse{AttachID: "a1", Session: st.sessionInfo()}, nil
	})
	f.handle(daemon.VerbSnapshotFetch, func(json.RawMessage) (any, *daemon.Error) {
		return &daemon.SnapshotFetchResponse{PaneID: testPane, Encoded: st.encode()}, nil
	})
	f.handle(daemon.VerbDetach, func(json.RawMessage) (any, *daemon.Error) {
		return &daemon.DetachResponse{Detached: true}, nil
	})

	cli, err := dialFake(t, f.ep)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	m := New(cli, Options{
		Name:   "test",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		// Short enough that the tests are quick, long enough that a settle
		// window is still a real window on a loaded machine.
		ResyncSettle:  5 * time.Millisecond,
		ResyncMaxWait: 50 * time.Millisecond,
	})
	t.Cleanup(func() { _ = m.Close() })
	return &fixture{f: f, m: m, st: st, cli: cli}
}

// mirror returns the Manager's mirror for the one test pane, seeded.
func (fx *fixture) mirror(t *testing.T) *mirror {
	t.Helper()
	// Backend only answers for a pane the Manager has heard of.
	if _, err := fx.m.List(context.Background()); err != nil {
		t.Fatalf("List: %v", err)
	}
	if _, ok := fx.m.Backend(testSession, testPane); !ok {
		t.Fatal("Backend has no mirror for the test pane")
	}
	return fx.m.mirrorFor(testSession, testPane)
}

// eventually polls until want matches, which is how an eventually-consistent
// mirror is asserted on without a sleep that is either flaky or slow.
func eventually(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// testEndpoint returns a control endpoint this platform can actually serve.
//
// A unix socket path is not an endpoint on Windows — the transport refuses
// anything without a \\.\pipe\ prefix, by design, because a "socket" there
// would be a file nobody listens on. Hardcoding hv.sock meant every test in
// this package failed on Windows for the same irrelevant reason, which is how
// a suite ends up only ever proving things about one platform.
func testEndpoint(t *testing.T) daemon.Endpoint {
	t.Helper()
	if runtime.GOOS != "windows" {
		return daemon.Endpoint{Addr: testsock.Path(t, "hv.sock")}
	}
	// Pipe names are a flat namespace with a length limit, so the test name is
	// trimmed and stripped of the characters a name may not carry.
	name := strings.Map(func(r rune) rune {
		if r == '\\' || r == '/' || r == ':' || r == ' ' {
			return '-'
		}
		return r
	}, t.Name())
	if len(name) > 80 {
		name = name[:80]
	}
	return daemon.Endpoint{Addr: fmt.Sprintf(`\\.\pipe\hv-remote-test-%d-%s`, os.Getpid(), name)}
}

// dialFake dials the fake daemon, retrying the handshake.
//
// The retry is for Windows and it is a test-harness concession, not a product
// one. Every fake in this package holds its own named pipe with its own pending
// instances, a suite's worth of them exist at once, and a client's owner check
// opens the pipe on its own account before the real dial — so an individual
// handshake can lose a race it will win a moment later. The product does not
// retry its handshake and must not need to: `hv new`, `ls`, `attach` and `kill`
// are verified by hand against a real daemon on Windows.
func dialFake(t *testing.T, ep daemon.Endpoint) (*daemon.Client, error) {
	t.Helper()
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		cli, err := daemon.Dial(ctx, daemon.ClientOptions{Endpoint: ep, Name: "remote-test"})
		cancel()
		if err == nil {
			return cli, nil
		}
		last = err
		time.Sleep(50 * time.Millisecond)
	}
	return nil, last
}

// Older daemons acknowledge pane.zoom but omit zoomed from the session list.
func TestZoomWithLegacySessionList(t *testing.T) {
	fx := newFixture(t, 40, 6)
	ctx := context.Background()
	fx.f.handle(daemon.VerbPaneZoom, func(raw json.RawMessage) (any, *daemon.Error) {
		var req daemon.PaneZoomRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Error(err)
		}
		return &daemon.PaneZoomResponse{Zoomed: req.Zoom}, nil
	})
	if _, err := fx.m.Get(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{true, false} {
		if err := fx.m.Zoom(ctx, testSession, testPane, want); err != nil {
			t.Fatal(err)
		}
		info, err := fx.m.Get(ctx, testSession)
		if err != nil || (info.Zoomed == testPane) != want {
			t.Fatalf("zoom %v: got %q, err %v", want, info.Zoomed, err)
		}
	}
}
