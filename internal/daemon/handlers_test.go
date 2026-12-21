package daemon

// Tests for Phase 2e's handler set.
//
// Everything here runs against a FAKE session.Manager, deliberately: the real
// one is being written in another lane, and the daemon is only allowed to know
// the interface. The fake is not a stub — it implements the two Manager rules
// the daemon has to cooperate with (never block an emit, keep the
// smallest-attached-viewport sum) so that the tests can assert the daemon
// honours them.
//
// Every socket lives in t.TempDir(). Nothing here starts a process, touches
// ~/.claude, or goes near a real control endpoint.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// ---------------------------------------------------------------------------
// The fake Manager
// ---------------------------------------------------------------------------

type fakeSub struct {
	ch   chan session.Event
	dead bool
}

type fakeSession struct {
	info     session.Info
	backends map[session.PaneID]*pane.Fake
	subs     map[*fakeSub]struct{}
	clients  map[string][2]int // client -> cols,rows
}

type fakeResize struct {
	session    session.ID
	client     string
	cols, rows int
}

type fakeManager struct {
	mu       sync.Mutex
	seq      int
	sessions map[session.ID]*fakeSession

	// The counters that must stay at zero for a detach or a dropped socket.
	kills      int
	paneCloses int

	writes  [][]byte
	resizes []fakeResize

	// Injected failures.
	errCreate   error
	errWrite    error
	errSnapshot error

	// blockWrite, when non-nil, parks Write until it is closed.
	blockWrite chan struct{}

	// subCap sizes a subscriber's channel. Deliberately tiny by default: a
	// daemon that only drains fast enough for a roomy channel is not draining.
	subCap int

	// maxEmit is the longest any emit took. The Manager contract says an emit
	// must never wait on a subscriber, and the daemon's job is to make sure
	// nothing downstream can make it.
	maxEmitNanos atomic.Int64
	emitDropped  atomic.Uint64
}

func newFakeManager() *fakeManager {
	return &fakeManager{sessions: map[session.ID]*fakeSession{}, subCap: 1}
}

var _ session.Manager = (*fakeManager)(nil)

type fakeNotFound struct{ msg string }

func (e fakeNotFound) Error() string  { return e.msg }
func (e fakeNotFound) NotFound() bool { return true }

func (m *fakeManager) Create(_ context.Context, spec session.CreateSpec) (session.Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.errCreate != nil {
		return session.Info{}, m.errCreate
	}
	m.seq++
	id := session.ID(fmt.Sprintf("s%d", m.seq))
	fs := &fakeSession{
		info: session.Info{
			ID: id, Name: spec.Name, Workspace: "main",
			Created: time.Now(),
		},
		backends: map[session.PaneID]*pane.Fake{},
		subs:     map[*fakeSub]struct{}{},
		clients:  map[string][2]int{},
	}
	m.sessions[id] = fs
	if spec.Cols > 0 && spec.Rows > 0 {
		fs.clients["creator"] = [2]int{spec.Cols, spec.Rows}
	}
	if spec.First != nil {
		m.addPaneLocked(fs, *spec.First)
	}
	return fs.info, nil
}

func (m *fakeManager) addPaneLocked(fs *fakeSession, spec session.PaneSpec) session.PaneInfo {
	m.seq++
	pid := session.PaneID(fmt.Sprintf("p%d", m.seq))
	cols, rows := m.effectiveLocked(fs)
	fs.backends[pid] = pane.NewFake(cols, rows)
	info := session.PaneInfo{
		ID: pid, Cols: cols, Rows: rows, Pid: 1000 + m.seq,
		Command:  spec.Command,
		Geometry: layout.Info{ID: layout.ID(pid), Leaf: true},
	}
	fs.info.Panes = append(fs.info.Panes, info)
	fs.info.Focused = pid
	return info
}

// effectiveLocked is the smallest attached viewport, which is what a session's
// panes must be sized to.
func (m *fakeManager) effectiveLocked(fs *fakeSession) (int, int) {
	cols, rows := 80, 24
	first := true
	for _, v := range fs.clients {
		if v[0] <= 0 || v[1] <= 0 {
			continue
		}
		if first || v[0] < cols {
			cols = v[0]
		}
		if first || v[1] < rows {
			rows = v[1]
		}
		first = false
	}
	return cols, rows
}

func (m *fakeManager) List(context.Context) ([]session.Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]session.Info, 0, len(m.sessions))
	for _, fs := range m.sessions {
		out = append(out, fs.infoCopy())
	}
	return out, nil
}

func (fs *fakeSession) infoCopy() session.Info {
	in := fs.info
	in.Panes = append([]session.PaneInfo(nil), fs.info.Panes...)
	in.Attached = len(fs.subs)
	return in
}

func (m *fakeManager) Get(_ context.Context, id session.ID) (session.Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fs, ok := m.sessions[id]
	if !ok {
		return session.Info{}, fakeNotFound{msg: fmt.Sprintf("fake: no such session %q", id)}
	}
	return fs.infoCopy(), nil
}

func (m *fakeManager) Kill(_ context.Context, id session.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	fs, ok := m.sessions[id]
	if !ok {
		return fakeNotFound{msg: "fake: no such session"}
	}
	m.kills++
	delete(m.sessions, id)
	for s := range fs.subs {
		close(s.ch)
		s.dead = true
	}
	return nil
}

func (m *fakeManager) NewPane(_ context.Context, id session.ID, spec session.PaneSpec) (session.PaneInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fs, ok := m.sessions[id]
	if !ok {
		return session.PaneInfo{}, fakeNotFound{msg: "fake: no such session"}
	}
	return m.addPaneLocked(fs, spec), nil
}

func (m *fakeManager) ClosePane(_ context.Context, id session.ID, p session.PaneID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	fs, ok := m.sessions[id]
	if !ok {
		return fakeNotFound{msg: "fake: no such session"}
	}
	for i, have := range fs.info.Panes {
		if have.ID == p {
			m.paneCloses++
			fs.info.Panes = append(fs.info.Panes[:i], fs.info.Panes[i+1:]...)
			if b := fs.backends[p]; b != nil {
				_ = b.Close()
				delete(fs.backends, p)
			}
			return nil
		}
	}
	return fakeNotFound{msg: "fake: no such pane"}
}

func (m *fakeManager) Write(ctx context.Context, id session.ID, p session.PaneID, b []byte) error {
	m.mu.Lock()
	block := m.blockWrite
	if m.errWrite != nil {
		err := m.errWrite
		m.mu.Unlock()
		return err
	}
	fs, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return fakeNotFound{msg: "fake: no such session"}
	}
	if _, ok := fs.backends[p]; !ok {
		m.mu.Unlock()
		return errors.New("fake: unknown pane")
	}
	m.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	m.writes = append(m.writes, append([]byte(nil), b...))
	m.mu.Unlock()
	return nil
}

func (m *fakeManager) Resize(_ context.Context, id session.ID, client string, cols, rows int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resizes = append(m.resizes, fakeResize{session: id, client: client, cols: cols, rows: rows})
	fs, ok := m.sessions[id]
	if !ok {
		return fakeNotFound{msg: "fake: no such session"}
	}
	if cols <= 0 || rows <= 0 {
		delete(fs.clients, client)
	} else {
		fs.clients[client] = [2]int{cols, rows}
	}
	c, r := m.effectiveLocked(fs)
	for i := range fs.info.Panes {
		fs.info.Panes[i].Cols, fs.info.Panes[i].Rows = c, r
		if b := fs.backends[fs.info.Panes[i].ID]; b != nil {
			_ = b.Resize(c, r)
		}
	}
	return nil
}

func (m *fakeManager) Focus(context.Context, session.ID, session.PaneID) error { return nil }
func (m *fakeManager) Zoom(context.Context, session.ID, session.PaneID, bool) error {
	return nil
}

func (m *fakeManager) Snapshot(_ context.Context, id session.ID, p session.PaneID, _ int) ([]byte, error) {
	m.mu.Lock()
	if m.errSnapshot != nil {
		err := m.errSnapshot
		m.mu.Unlock()
		return nil, err
	}
	fs, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return nil, fakeNotFound{msg: "fake: no such session"}
	}
	b := fs.backends[p]
	m.mu.Unlock()
	if b == nil {
		return nil, fakeNotFound{msg: "fake: no such pane"}
	}
	snap, err := b.Snapshot()
	if err != nil {
		return nil, err
	}
	return pane.EncodeSnapshot(snap)
}

func (m *fakeManager) Backend(id session.ID, p session.PaneID) (pane.PaneBackend, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fs, ok := m.sessions[id]
	if !ok {
		return nil, false
	}
	b, ok := fs.backends[p]
	if !ok {
		return nil, false
	}
	return b, true
}

func (m *fakeManager) Subscribe(_ context.Context, id session.ID) (<-chan session.Event, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fs, ok := m.sessions[id]
	if !ok {
		return nil, nil, fakeNotFound{msg: fmt.Sprintf("fake: no such session %q", id)}
	}
	s := &fakeSub{ch: make(chan session.Event, m.subCap)}
	fs.subs[s] = struct{}{}
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(fs.subs, s)
		})
	}
	return s.ch, cancel, nil
}

func (m *fakeManager) Close() error { return nil }

// emit fans an event out the way the Manager contract requires: without ever
// waiting on a subscriber.
func (m *fakeManager) emit(id session.ID, ev session.Event) {
	start := time.Now()
	m.mu.Lock()
	fs := m.sessions[id]
	var subs []*fakeSub
	if fs != nil {
		for s := range fs.subs {
			subs = append(subs, s)
		}
	}
	m.mu.Unlock()
	for _, s := range subs {
		select {
		case s.ch <- ev:
		default:
			m.emitDropped.Add(1)
		}
	}
	if d := time.Since(start).Nanoseconds(); d > m.maxEmitNanos.Load() {
		m.maxEmitNanos.Store(d)
	}
}

func (m *fakeManager) subCount(id session.ID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fs := m.sessions[id]; fs != nil {
		return len(fs.subs)
	}
	return 0
}

// pendingEvents is how many events are sitting in subscriber channels. If the
// daemon is draining, this returns to zero; if it is not, the Manager is being
// back-pressured and a real pane's PTY would be stalling.
func (m *fakeManager) pendingEvents(id session.ID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	if fs := m.sessions[id]; fs != nil {
		for s := range fs.subs {
			n += len(s.ch)
		}
	}
	return n
}

func (m *fakeManager) counters() (kills, closes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.kills, m.paneCloses
}

func (m *fakeManager) resizeCalls() []fakeResize {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]fakeResize(nil), m.resizes...)
}

func (m *fakeManager) pastesFor(id session.ID, p session.PaneID) [][]byte {
	m.mu.Lock()
	fs := m.sessions[id]
	var b *pane.Fake
	if fs != nil {
		b = fs.backends[p]
	}
	m.mu.Unlock()
	if b == nil {
		return nil
	}
	// Fake.Pastes is appended under the Fake's own mutex, from the daemon's
	// handler goroutine. Touching any locking method first (Cursor takes the
	// same mutex) gives this read a real happens-before edge with that append
	// — a socket round trip does not, as far as the race detector is
	// concerned.
	_ = b.Cursor()
	return append([][]byte(nil), b.Pastes...)
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

func newManagerServer(t *testing.T, mgr session.Manager, queue int) (*Server, Endpoint) {
	t.Helper()
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{
		Transport:        DefaultTransport(),
		Endpoint:         ep,
		Logger:           quietLogger(),
		Version:          "test",
		HandshakeTimeout: 2 * time.Second,
		// Long enough that a client which stops reading for a moment is told
		// it missed events rather than simply disconnected. Conn.SendEvent
		// still bounds the write, so a client that never reads again goes.
		WriteTimeout: 10 * time.Second,
		Manager:      mgr,
		EventQueue:   queue,
	})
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

// seedSession creates a session with one pane and returns both IDs.
func seedSession(t *testing.T, mgr *fakeManager) (session.ID, session.PaneID) {
	t.Helper()
	info, err := mgr.Create(context.Background(), session.CreateSpec{
		Name: "seed", First: &session.PaneSpec{Command: []string{"claude"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Panes) != 1 {
		t.Fatalf("seed session has %d panes", len(info.Panes))
	}
	return info.ID, info.Panes[0].ID
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// nextEvent waits for one event of the given kind, skipping others.
func nextEvent(t *testing.T, c *Client, kind EventKind, within time.Duration) Event {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				t.Fatalf("event stream closed while waiting for %q", kind)
			}
			if ev.Kind == kind {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %q event within %s", kind, within)
		}
	}
}

// ---------------------------------------------------------------------------
// Registration and the plain verbs
// ---------------------------------------------------------------------------

func TestEveryVerbHasAHandlerWhenAManagerIsWired(t *testing.T) {
	mgr := newFakeManager()
	srv, _ := newManagerServer(t, mgr, 0)
	srv.mu.RLock()
	defer srv.mu.RUnlock()
	for v := range Verbs {
		if srv.handlers[v] == nil {
			t.Errorf("verb %q has no handler; a client would see CodeUnimplemented", v)
		}
	}
}

func TestWithoutAManagerThePaneVerbsAreStillUnimplemented(t *testing.T) {
	// Phase 2a's behaviour must survive: a server with no Manager is a
	// transport, and says so rather than panicking.
	_, ep := newTestServer(t, nil)
	c := dialTest(t, ep)
	_, err := c.ListSessions(context.Background())
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeUnimplemented {
		t.Fatalf("err = %v, want %s", err, CodeUnimplemented)
	}
}

func TestSessionAndPaneVerbsOverASocket(t *testing.T) {
	mgr := newFakeManager()
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)
	ctx := context.Background()

	si, err := c.CreateSession(ctx, SessionCreateRequest{Name: "work", CWD: "/tmp", Command: []string{"claude"}, Cols: 100, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	if si.ID == "" || si.Name != "work" || len(si.Panes) != 1 {
		t.Fatalf("session = %+v", si)
	}
	if si.Focused != si.Panes[0].ID {
		t.Errorf("focused %q, want the first pane %q", si.Focused, si.Panes[0].ID)
	}
	if si.Workspace != "main" {
		t.Errorf("workspace = %q", si.Workspace)
	}
	var lay SessionLayout
	if err := json.Unmarshal(si.Layout, &lay); err != nil {
		t.Fatalf("layout did not decode: %v", err)
	}
	if len(lay.Nodes) != 1 || string(lay.Nodes[0].ID) != si.Panes[0].ID {
		t.Errorf("layout nodes = %+v", lay.Nodes)
	}
	if si.Panes[0].Command[0] != "claude" || si.Panes[0].PID == 0 {
		t.Errorf("pane = %+v", si.Panes[0])
	}

	list, err := c.ListSessions(ctx)
	if err != nil || len(list) != 1 || list[0].ID != si.ID {
		t.Fatalf("list = %+v, err %v", list, err)
	}

	// A second pane, split left/right.
	p2, err := c.CreatePane(ctx, PaneCreateRequest{SessionID: si.ID, SplitFrom: si.Panes[0].ID, Direction: SplitHorizontal})
	if err != nil {
		t.Fatal(err)
	}
	if p2.SessionID != si.ID || p2.ID == si.Panes[0].ID {
		t.Fatalf("pane = %+v", p2)
	}

	// Write, resize, snapshot, close.
	n, err := c.WritePane(ctx, si.ID, p2.ID, []byte("ls\r"), false)
	if err != nil || n != 3 {
		t.Fatalf("write = %d, %v", n, err)
	}
	cols, rows, err := c.ResizePane(ctx, si.ID, p2.ID, 60, 20)
	if err != nil || cols != 60 || rows != 20 {
		t.Fatalf("resize = %dx%d, %v", cols, rows, err)
	}
	snap, err := c.FetchSnapshot(ctx, SnapshotFetchRequest{SessionID: si.ID, PaneID: p2.ID})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version != int(pane.SnapshotVersion) {
		t.Errorf("snapshot version %d, want %d", snap.Version, pane.SnapshotVersion)
	}
	decoded, err := pane.DecodeSnapshot(snap.Encoded)
	if err != nil {
		t.Fatalf("snapshot did not decode: %v", err)
	}
	if decoded.Cols != 60 || decoded.Rows != 20 {
		t.Errorf("snapshot is %dx%d, want the resized 60x20", decoded.Cols, decoded.Rows)
	}
	if err := c.ClosePane(ctx, si.ID, p2.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := c.KillSession(ctx, si.ID, true); err != nil {
		t.Fatal(err)
	}
	if list, err := c.ListSessions(ctx); err != nil || len(list) != 0 {
		t.Fatalf("after kill: %+v, %v", list, err)
	}
	kills, closes := mgr.counters()
	if kills != 1 || closes != 1 {
		t.Errorf("kills=%d paneCloses=%d, want exactly the ones the client asked for", kills, closes)
	}
}

func TestPingAndShutdownSeeTheManagersSessions(t *testing.T) {
	mgr := newFakeManager()
	seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)
	ctx := context.Background()

	pr, err := c.Ping(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Sessions != 1 {
		t.Fatalf("ping reported %d sessions", pr.Sessions)
	}
	// A stray shutdown must not take the user's agents with it.
	err = c.Shutdown(ctx, false)
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeBadRequest {
		t.Fatalf("unforced shutdown err = %v, want %s", err, CodeBadRequest)
	}
	if kills, closes := mgr.counters(); kills != 0 || closes != 0 {
		t.Fatalf("a refused shutdown touched panes: kills=%d closes=%d", kills, closes)
	}
}

// ---------------------------------------------------------------------------
// The paste gate's protocol half
// ---------------------------------------------------------------------------

// stuckInput models a runner and a backend sharing an undrained input pipe.
type stuckInput struct {
	*fakeManager
	*stuckBackend
}

type stuckBackend struct {
	pane.PaneBackend
	drain chan struct{}
	calls atomic.Int32
}

func (s *stuckInput) Backend(session.ID, session.PaneID) (pane.PaneBackend, bool) {
	return s.stuckBackend, true
}

func (s *stuckInput) Write(context.Context, session.ID, session.PaneID, []byte) error {
	return s.block()
}

func (s *stuckBackend) Paste([]byte) error          { return s.block() }
func (s *stuckBackend) SendKey(pane.KeyEvent) error { return s.block() }
func (s *stuckBackend) block() error {
	s.calls.Add(1)
	<-s.drain
	return nil
}

func TestStuckPaneWriteTimeout(t *testing.T) {
	for _, kind := range []string{"raw", "paste", "key"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mgr := &stuckInput{newFakeManager(), &stuckBackend{drain: make(chan struct{})}}
				h := &managerHandlers{mgr: mgr}
				// Release even an unbounded write so a regression fails instead of hanging.
				release := time.AfterFunc(2*backendCallGrace, func() { close(mgr.drain) })
				start := time.Now()
				var err error
				if kind == "key" {
					_, err = h.paneInput(t.Context(), nil, []byte(`{"sessionId":"s","paneId":"p","key":{"code":"enter"}}`))
				} else {
					payload, _ := json.Marshal(PaneWriteRequest{
						SessionID: "s", PaneID: "p", Data: []byte("hello"), Bracketed: kind == "paste",
					})
					_, err = h.paneWrite(t.Context(), nil, payload)
				}
				if release.Stop() {
					close(mgr.drain)
				}
				synctest.Wait()
				var pe *Error
				if !errors.As(err, &pe) || pe.Code != CodePaneWriteTimeout || !strings.Contains(pe.Message, "timed out") {
					t.Fatalf("want pane write timeout, got %v", err)
				}
				if elapsed := time.Since(start); elapsed != backendCallGrace || mgr.calls.Load() != 1 {
					t.Fatalf("elapsed %s, writes %d", elapsed, mgr.calls.Load())
				}
			})
		})
	}
}

func TestBracketedWriteGoesThroughTheBackendAsOnePaste(t *testing.T) {
	// The gate (ADR-001, zellij#3865): a multi-line paste must reach the pane
	// as ONE paste, unsplit, and the daemon must not wrap it itself — only the
	// backend knows whether the program enabled DECSET 2004, and only the
	// backend's path sanitises.
	mgr := newFakeManager()
	sid, pid := seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)

	text := []byte("line one\nline two\nline three\n")
	n, err := c.WritePane(context.Background(), string(sid), string(pid), text, true)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(text) {
		t.Fatalf("n = %d, want %d", n, len(text))
	}
	pastes := mgr.pastesFor(sid, pid)
	if len(pastes) != 1 {
		t.Fatalf("got %d pastes, want exactly 1; N writes is zellij#3865", len(pastes))
	}
	if string(pastes[0]) != string(text) {
		t.Fatalf("paste payload = %q, want the text verbatim", pastes[0])
	}
	if strings.Contains(string(pastes[0]), input.PasteStart) {
		t.Fatal("the daemon pre-wrapped the payload; wrapping is the backend's job")
	}
	// Nothing reached the raw PTY write path.
	mgr.mu.Lock()
	raw := len(mgr.writes)
	mgr.mu.Unlock()
	if raw != 0 {
		t.Fatalf("%d raw writes; a bracketed write must not go through Manager.Write", raw)
	}
}

func TestRawWriteWithPasteMarkersIsRefused(t *testing.T) {
	// A pre-wrapped payload on the raw path bypasses the sanitiser, and an
	// embedded end marker then turns the rest of the clipboard into typed
	// input with Enter attached. Refuse it at the protocol boundary.
	mgr := newFakeManager()
	sid, pid := seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)

	for _, payload := range [][]byte{
		[]byte(input.PasteStart + "rm -rf /\n" + input.PasteEnd),
		[]byte("safe" + input.PasteEnd + "rm -rf /\n"),
	} {
		_, err := c.WritePane(context.Background(), string(sid), string(pid), payload, false)
		var pe *Error
		if !errors.As(err, &pe) || pe.Code != CodeBadRequest {
			t.Fatalf("raw write of %q: err = %v, want %s", payload, err, CodeBadRequest)
		}
	}
	mgr.mu.Lock()
	raw := len(mgr.writes)
	mgr.mu.Unlock()
	if raw != 0 {
		t.Fatalf("%d marker-carrying payloads reached the pane", raw)
	}
}

// ---------------------------------------------------------------------------
// Attach and the event path
// ---------------------------------------------------------------------------

func TestAttachPushesEventsAndDetachStopsThem(t *testing.T) {
	mgr := newFakeManager()
	mgr.subCap = 8
	sid, pid := seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 0)
	a := dialTest(t, ep)
	b := dialTest(t, ep)
	ctx := context.Background()

	ra, err := a.Attach(ctx, AttachRequest{SessionID: string(sid), Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if ra.AttachID == "" || len(ra.Session.Panes) != 1 {
		t.Fatalf("attach response = %+v", ra)
	}
	if _, err := b.Attach(ctx, AttachRequest{SessionID: string(sid)}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "two subscriptions", func() bool { return mgr.subCount(sid) == 2 })

	// Output reaches both clients, with bytes and a per-pane sequence. (That
	// the daemon copies the Manager's buffer is pinned separately, in
	// TestTranslateCopiesTheManagersBuffer: asserting it here would mean the
	// test itself racing the daemon for the buffer.)
	mgr.emit(sid, session.Event{Kind: session.EventPaneOutput, Session: sid, Pane: pid, Data: []byte("hello from the agent")})
	for i, cl := range []*Client{a, b} {
		ev := nextEvent(t, cl, EventPaneOutput, 3*time.Second)
		var out PaneOutputEvent
		if err := UnmarshalPayload(ev.Payload, &out); err != nil {
			t.Fatal(err)
		}
		if string(out.Data) != "hello from the agent" {
			t.Fatalf("client %d got %q", i, out.Data)
		}
		if out.Seq != 1 || out.PaneID != string(pid) || out.SessionID != string(sid) {
			t.Fatalf("client %d event = %+v", i, out)
		}
	}
	mgr.emit(sid, session.Event{Kind: session.EventPaneOutput, Session: sid, Pane: pid, Data: []byte("more")})
	ev := nextEvent(t, a, EventPaneOutput, 3*time.Second)
	var out PaneOutputEvent
	_ = UnmarshalPayload(ev.Payload, &out)
	if out.Seq != 2 {
		t.Fatalf("seq = %d, want 2; a client uses a gap to decide to resync", out.Seq)
	}

	// Layout and exit events translate.
	mgr.emit(sid, session.Event{Kind: session.EventLayout, Session: sid, Pane: pid})
	lev := nextEvent(t, a, EventLayout, 3*time.Second)
	var le LayoutEvent
	_ = UnmarshalPayload(lev.Payload, &le)
	if le.SessionID != string(sid) {
		t.Fatalf("layout event = %+v", le)
	}
	mgr.emit(sid, session.Event{Kind: session.EventPaneExit, Session: sid, Pane: pid, ExitErr: "signal: killed"})
	xev := nextEvent(t, a, EventPaneExit, 3*time.Second)
	var xe PaneExitEvent
	_ = UnmarshalPayload(xev.Payload, &xe)
	if xe.ExitErr != "signal: killed" || xe.PaneID != string(pid) {
		t.Fatalf("exit event = %+v", xe)
	}

	// Detach stops the stream for a and leaves b alone — and does not go near
	// a pane.
	if err := a.Detach(ctx, ra.AttachID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "one subscription", func() bool { return mgr.subCount(sid) == 1 })
	mgr.emit(sid, session.Event{Kind: session.EventPaneOutput, Session: sid, Pane: pid, Data: []byte("after detach")})
	nextEvent(t, b, EventPaneOutput, 3*time.Second)
	select {
	case ev, ok := <-a.Events():
		if ok {
			t.Fatalf("a detached client still received %q", ev.Kind)
		}
	case <-time.After(200 * time.Millisecond):
	}
	if kills, closes := mgr.counters(); kills != 0 || closes != 0 {
		t.Fatalf("detach ended something: kills=%d closes=%d", kills, closes)
	}
}

func TestAttachRegistersAndDetachForgetsThisClientsViewport(t *testing.T) {
	// The smallest-attached-viewport rule only works if the daemon tells the
	// Manager WHICH client a size belongs to, and takes it back when that
	// client leaves. Otherwise the session stays clamped to the size of a
	// terminal that closed hours ago.
	mgr := newFakeManager()
	sid, pid := seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 0)
	big := dialTest(t, ep)
	small := dialTest(t, ep)
	ctx := context.Background()

	if _, err := big.Attach(ctx, AttachRequest{SessionID: string(sid), Cols: 120, Rows: 40}); err != nil {
		t.Fatal(err)
	}
	rs, err := small.Attach(ctx, AttachRequest{SessionID: string(sid), Cols: 40, Rows: 10})
	if err != nil {
		t.Fatal(err)
	}
	info, err := mgr.Get(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if info.Panes[0].Cols != 40 || info.Panes[0].Rows != 10 {
		t.Fatalf("pane is %dx%d, want the smallest client's 40x10", info.Panes[0].Cols, info.Panes[0].Rows)
	}
	// Two distinct client identities, or the rule cannot work at all.
	seen := map[string]bool{}
	for _, r := range mgr.resizeCalls() {
		if r.cols > 0 {
			seen[r.client] = true
		}
	}
	if len(seen) != 2 {
		t.Fatalf("resize clients = %v, want one per connection", seen)
	}

	// Detaching the small client gives the session back its size.
	if err := small.Detach(ctx, rs.AttachID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the session to grow back", func() bool {
		in, err := mgr.Get(ctx, sid)
		return err == nil && in.Panes[0].Cols == 120 && in.Panes[0].Rows == 40
	})

	// So does a hard disconnect, with no detach at all.
	if _, err := small.Attach(ctx, AttachRequest{SessionID: string(sid), Cols: 30, Rows: 8}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the session to shrink", func() bool {
		in, _ := mgr.Get(ctx, sid)
		return in.Panes[0].Cols == 30
	})
	_ = small.Close()
	waitFor(t, "a dropped connection to release its viewport", func() bool {
		in, err := mgr.Get(ctx, sid)
		return err == nil && in.Panes[0].Cols == 120
	})
	if kills, closes := mgr.counters(); kills != 0 || closes != 0 {
		t.Fatalf("a disconnect ended something: kills=%d closes=%d", kills, closes)
	}
	_ = pid
}

func TestClosedSubscriptionBecomesASessionClosedEvent(t *testing.T) {
	mgr := newFakeManager()
	mgr.subCap = 4
	sid, _ := seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)
	ctx := context.Background()

	ra, err := c.Attach(ctx, AttachRequest{SessionID: string(sid), Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	// Killing the session closes the stream.
	if err := mgr.Kill(ctx, sid); err != nil {
		t.Fatal(err)
	}
	nextEvent(t, c, EventSessionClosed, 3*time.Second)
	// The attachment is gone, and detaching it again is not an error.
	if err := c.Detach(ctx, ra.AttachID); err != nil {
		t.Fatalf("detach after the session closed: %v", err)
	}
	// The connection still works.
	if _, err := c.Ping(ctx); err != nil {
		t.Fatalf("ping after a closed session: %v", err)
	}
}

// ---------------------------------------------------------------------------
// THE test: a pane outlives its clients
// ---------------------------------------------------------------------------

func TestHardDisconnectDoesNotKillPanesAndTheGridSurvives(t *testing.T) {
	// This is the one the whole project exists for. Attach, make a pane, write
	// to its grid, then rip the socket away WITHOUT detaching — the way a
	// closed laptop lid or a SIGKILLed client does it. Reconnect and the pane
	// must still be there, byte for byte.
	mgr := newFakeManager()
	mgr.subCap = 4
	_, ep := newManagerServer(t, mgr, 0)
	ctx := context.Background()

	first := dialTest(t, ep)
	si, err := first.CreateSession(ctx, SessionCreateRequest{Name: "survivor", Command: []string{"claude"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	pid := si.Panes[0].ID
	if _, err := first.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	// Put something recognisable in the grid.
	backend, ok := mgr.Backend(session.ID(si.ID), session.PaneID(pid))
	if !ok {
		t.Fatal("no backend for the new pane")
	}
	fake := backend.(*pane.Fake)
	fake.SetCell(0, 0, pane.Cell{Content: "O", Width: 1})
	fake.SetCell(1, 0, pane.Cell{Content: "K", Width: 1})
	before, err := first.FetchSnapshot(ctx, SnapshotFetchRequest{SessionID: si.ID, PaneID: pid})
	if err != nil {
		t.Fatal(err)
	}

	// Hard kill: close the socket, no detach, no shutdown.
	_ = first.Close()
	waitFor(t, "the server to notice the dropped client", func() bool {
		return mgr.subCount(session.ID(si.ID)) == 0
	})

	if kills, closes := mgr.counters(); kills != 0 || closes != 0 {
		t.Fatalf("a dropped socket ended panes: kills=%d paneCloses=%d", kills, closes)
	}

	// Reconnect: the session and the pane are still there, and the grid is
	// intact.
	second := dialTest(t, ep)
	list, err := second.ListSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != si.ID || len(list[0].Panes) != 1 {
		t.Fatalf("after reattach the sessions are %+v", list)
	}
	if list[0].Panes[0].Exited {
		t.Fatal("the pane exited when its client left")
	}
	after, err := second.FetchSnapshot(ctx, SnapshotFetchRequest{SessionID: si.ID, PaneID: pid})
	if err != nil {
		t.Fatal(err)
	}
	gotBefore, err := pane.DecodeSnapshot(before.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	gotAfter, err := pane.DecodeSnapshot(after.Encoded)
	if err != nil {
		t.Fatal(err)
	}
	cellsBefore := gotBefore.Grid[0].Cells(gotBefore.Cols)
	cellsAfter := gotAfter.Grid[0].Cells(gotAfter.Cols)
	if cellsAfter[0].Content != "O" || cellsAfter[1].Content != "K" {
		t.Fatalf("grid row 0 after reattach = %+v", cellsAfter[:2])
	}
	if cellsBefore[0] != cellsAfter[0] || cellsBefore[1] != cellsAfter[1] {
		t.Fatalf("the grid changed across the disconnect: %+v vs %+v", cellsBefore[:2], cellsAfter[:2])
	}
	// And it is still writable.
	if _, err := second.WritePane(ctx, si.ID, pid, []byte("still here\r"), false); err != nil {
		t.Fatalf("write after reattach: %v", err)
	}
}

func TestGracefulShutdownDoesNotKillPanes(t *testing.T) {
	mgr := newFakeManager()
	sid, _ := seedSession(t, mgr)
	srv, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)
	if _, err := c.Attach(context.Background(), AttachRequest{SessionID: string(sid), Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if kills, closes := mgr.counters(); kills != 0 || closes != 0 {
		t.Fatalf("shutdown ended panes: kills=%d closes=%d", kills, closes)
	}
	waitFor(t, "shutdown to drop every subscription", func() bool { return mgr.subCount(sid) == 0 })
	if _, err := mgr.Get(context.Background(), sid); err != nil {
		t.Errorf("the session did not survive the daemon: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Backpressure
// ---------------------------------------------------------------------------

// rawClient is a client that can stop reading its socket on command, which a
// *Client cannot: its read loop always drains.
type rawClient struct {
	t    *testing.T
	conn net.Conn
	enc  *Encoder
	dec  *Decoder
	seq  int
}

// readDeadline bounds the next raw read, so a test that is waiting for a frame
// that never comes fails with its own message instead of hanging until the
// package timeout.
func (rc *rawClient) readDeadline(d time.Duration) {
	rc.t.Helper()
	if err := rc.conn.SetReadDeadline(time.Now().Add(d)); err != nil {
		rc.t.Fatalf("raw read deadline: %v", err)
	}
}

func dialRaw(t *testing.T, ep Endpoint) *rawClient {
	t.Helper()
	conn, err := DefaultTransport().Dial(context.Background(), ep)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	rc := &rawClient{t: t, conn: conn, enc: NewEncoder(conn), dec: NewDecoder(conn)}
	rc.call(VerbHello, &HelloRequest{Proto: ProtoVersion, ClientName: "raw"})
	rc.awaitResponse()
	return rc
}

func (rc *rawClient) call(v Verb, req any) {
	rc.t.Helper()
	raw, err := MarshalPayload(req)
	if err != nil {
		rc.t.Fatal(err)
	}
	rc.seq++
	if err := rc.enc.Encode(&Frame{
		Proto: ProtoVersion, Type: FrameRequest, ID: fmt.Sprintf("x%d", rc.seq), Verb: v, Payload: raw,
	}); err != nil {
		rc.t.Fatalf("raw send %s: %v", v, err)
	}
}

// awaitResponse reads until the next response frame, returning it.
func (rc *rawClient) awaitResponse() *Frame {
	rc.t.Helper()
	for {
		f, err := rc.dec.Decode()
		if err != nil {
			rc.t.Fatalf("raw decode: %v", err)
		}
		if f.Type == FrameResponse {
			return f
		}
	}
}

func TestASlowClientNeverBlocksTheManagerAndIsToldToResync(t *testing.T) {
	mgr := newFakeManager()
	// A roomy subscriber channel, deliberately: with a one-deep one the
	// MANAGER absorbs the loss and the daemon's own queue is never tested.
	// What is under test is the link after the Manager — that the daemon keeps
	// draining and takes the loss itself.
	mgr.subCap = 512
	sid, pid := seedSession(t, mgr)
	// A small per-attachment queue so drops happen in a few events, not a few
	// thousand.
	srv, ep := newManagerServer(t, mgr, 4)

	// The wedged client: attaches, then stops reading its socket entirely.
	wedged := dialRaw(t, ep)
	wedged.call(VerbAttach, &AttachRequest{SessionID: string(sid), Cols: 80, Rows: 24})
	attachResp := wedged.awaitResponse()
	var ar AttachResponse
	if err := UnmarshalPayload(attachResp.Payload, &ar); err != nil {
		t.Fatal(err)
	}
	// From here on the raw client reads nothing.

	// A healthy client, to prove one wedged client starves nobody.
	healthy := dialTest(t, ep)
	if _, err := healthy.Attach(context.Background(), AttachRequest{SessionID: string(sid), Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "two subscriptions", func() bool { return mgr.subCount(sid) == 2 })

	// Flood. 64 KiB per event fills the socket buffers fast.
	blob := make([]byte, 64<<10)
	for i := range blob {
		blob[i] = 'a' + byte(i%26)
	}
	start := time.Now()
	for i := 0; i < 200; i++ {
		mgr.emit(sid, session.Event{Kind: session.EventPaneOutput, Session: sid, Pane: pid, Data: blob})
	}
	elapsed := time.Since(start)

	// (1) The Manager was never made to wait on a subscriber.
	if elapsed > 5*time.Second {
		t.Fatalf("200 emits took %s; something downstream is applying backpressure", elapsed)
	}
	if max := time.Duration(mgr.maxEmitNanos.Load()); max > 2*time.Second {
		t.Fatalf("one emit took %s; a pane's output pump would have stalled", max)
	}
	// (2) The daemon keeps draining even though a client is wedged.
	waitFor(t, "the Manager's queues to drain", func() bool { return mgr.pendingEvents(sid) == 0 })
	// (3) The healthy client is unaffected.
	nextEvent(t, healthy, EventPaneOutput, 5*time.Second)
	if _, err := healthy.Ping(context.Background()); err != nil {
		t.Fatalf("the healthy client's requests stopped working: %v", err)
	}

	// (4) The drop happened in the daemon, not in the Manager: the Manager was
	// drained and this attachment's bounded queue took the loss.
	att := peekAttachment(srv, ar.AttachID)
	if att == nil {
		t.Fatal("the wedged attachment is gone; the daemon disconnected it instead of dropping events")
	}
	waitFor(t, "the daemon to drop events for the wedged client", func() bool {
		return att.totalDrops.Load() > 0
	})

	// (5) When the wedged client resumes, it is told it missed events and must
	// repaint from a snapshot, rather than being handed a stream with a hole
	// in it.
	deadline := time.Now().Add(20 * time.Second)
	found := false
	for !found && time.Now().Before(deadline) {
		wedged.readDeadline(5 * time.Second)
		f, err := wedged.dec.Decode()
		if err != nil {
			t.Fatalf("raw decode after resuming (drops so far: %d): %v", att.totalDrops.Load(), err)
		}
		if f.Type == FrameEvent && f.Event == EventResync {
			var re ResyncEvent
			if err := UnmarshalPayload(f.Payload, &re); err != nil {
				t.Fatal(err)
			}
			if re.Dropped == 0 || re.SessionID != string(sid) || re.AttachID != ar.AttachID {
				t.Fatalf("resync event = %+v", re)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("the wedged client was never told to resync; it would paint a hole forever")
	}
}

// ---------------------------------------------------------------------------
// Errors, malformed input, cancellation, concurrency
// ---------------------------------------------------------------------------

func TestUnknownSessionAndPaneAreNotFoundNotInternal(t *testing.T) {
	mgr := newFakeManager()
	sid, pid := seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)
	ctx := context.Background()

	cases := []struct {
		name string
		call func() error
		code string
	}{
		{"attach", func() error {
			_, err := c.Attach(ctx, AttachRequest{SessionID: "nope"})
			return err
		}, CodeNotFound},
		{"kill", func() error { return c.KillSession(ctx, "nope", false) }, CodeNotFound},
		{"pane.create", func() error {
			_, err := c.CreatePane(ctx, PaneCreateRequest{SessionID: "nope"})
			return err
		}, CodeNotFound},
		{"pane.write/session", func() error {
			_, err := c.WritePane(ctx, "nope", "p1", []byte("x"), false)
			return err
		}, CodeNotFound},
		{"pane.write/pane", func() error {
			_, err := c.WritePane(ctx, string(sid), "nope", []byte("x"), false)
			return err
		}, CodeNotFound},
		{"pane.write/pane/bracketed", func() error {
			_, err := c.WritePane(ctx, string(sid), "nope", []byte("x"), true)
			return err
		}, CodeNotFound},
		{"pane.close", func() error { return c.ClosePane(ctx, string(sid), "nope", false) }, CodeNotFound},
		{"snapshot.fetch", func() error {
			_, err := c.FetchSnapshot(ctx, SnapshotFetchRequest{SessionID: string(sid), PaneID: "nope"})
			return err
		}, CodeNotFound},
		{"resize/session", func() error {
			_, _, err := c.ResizePane(ctx, "nope", string(pid), 10, 10)
			return err
		}, CodeNotFound},
		{"missing ids", func() error {
			_, err := c.WritePane(ctx, "", "", nil, false)
			return err
		}, CodeBadRequest},
		{"bad split direction", func() error {
			_, err := c.CreatePane(ctx, PaneCreateRequest{SessionID: string(sid), Direction: "diagonal"})
			return err
		}, CodeBadRequest},
		{"zero resize", func() error {
			_, _, err := c.ResizePane(ctx, string(sid), string(pid), 0, 0)
			return err
		}, CodeBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want a protocol error", err)
			}
			if pe.Code != tc.code {
				t.Fatalf("code = %q, want %q (message %q)", pe.Code, tc.code, pe.Message)
			}
		})
	}
}

func TestAGenuineManagerFailureIsInternal(t *testing.T) {
	mgr := newFakeManager()
	sid, pid := seedSession(t, mgr)
	mgr.errWrite = errors.New("the pty went away mid-write")
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)

	_, err := c.WritePane(context.Background(), string(sid), string(pid), []byte("x"), false)
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeInternal {
		t.Fatalf("err = %v, want %s", err, CodeInternal)
	}
	if !strings.Contains(pe.Message, "pty went away") {
		t.Fatalf("the message lost the cause: %q", pe.Message)
	}
}

func TestProtoErrorMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"nil-ish protocol error passthrough", &Error{Code: CodeShuttingDown, Message: "x"}, CodeShuttingDown},
		{"NotFound interface", fakeNotFound{msg: "gone"}, CodeNotFound},
		{"wrapped NotFound", fmt.Errorf("wrapping: %w", fakeNotFound{msg: "gone"}), CodeNotFound},
		{"layout.ErrNotFound", fmt.Errorf("x: %w", layout.ErrNotFound), CodeNotFound},
		{"layout.ErrOrient", fmt.Errorf("x: %w", layout.ErrOrient), CodeBadRequest},
		{"layout.ErrNoRoom", fmt.Errorf("x: %w", layout.ErrNoRoom), CodeBadRequest},
		{"snapshot version", fmt.Errorf("x: %w", pane.ErrSnapshotVersion), CodeInternal},
		{"context canceled", context.Canceled, CodeShuttingDown},
		{"message heuristic", errors.New("session frob: no such session"), CodeNotFound},
		{"anything else", errors.New("boom"), CodeInternal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := protoError(tc.err)
			if got == nil || got.Code != tc.code {
				t.Fatalf("protoError(%v) = %+v, want %s", tc.err, got, tc.code)
			}
		})
	}
	if protoError(nil) != nil {
		t.Error("protoError(nil) must be nil")
	}
}

func TestMalformedPayloadsAreBadRequests(t *testing.T) {
	mgr := newFakeManager()
	_, ep := newManagerServer(t, mgr, 0)
	rc := dialRaw(t, ep)

	for _, v := range []Verb{
		// session.list is left out on purpose: its request has no fields, so
		// there is nothing in it a client can get wrong, and json ignores the
		// rest (which is what keeps an older daemon talking to a newer
		// client).
		VerbSessionCreate, VerbSessionKill, VerbPaneCreate,
		VerbPaneWrite, VerbPaneResize, VerbPaneClose, VerbAttach, VerbDetach,
		VerbSnapshotFetch,
	} {
		rc.seq++
		if err := rc.enc.Encode(&Frame{
			Proto: ProtoVersion, Type: FrameRequest, ID: fmt.Sprintf("m%d", rc.seq), Verb: v,
			Payload: json.RawMessage(`{"sessionId": 17, "cols": "wide"}`),
		}); err != nil {
			t.Fatal(err)
		}
		f := rc.awaitResponse()
		if f.OK || f.Error == nil || f.Error.Code != CodeBadRequest {
			t.Fatalf("%s with a malformed payload: ok=%v err=%+v, want %s", v, f.OK, f.Error, CodeBadRequest)
		}
	}
	// The connection is still usable: a bad payload is the caller's problem,
	// not a reason to drop a terminal.
	rc.call(VerbPing, &PingRequest{})
	if f := rc.awaitResponse(); !f.OK {
		t.Fatalf("ping after malformed payloads: %+v", f.Error)
	}
}

func TestCancellingACallLeavesTheConnectionUsable(t *testing.T) {
	mgr := newFakeManager()
	sid, pid := seedSession(t, mgr)
	block := make(chan struct{})
	mgr.blockWrite = block
	_, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := c.WritePane(ctx, string(sid), string(pid), []byte("slow"), false)
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled call returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a cancelled call did not return")
	}
	close(block)
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatalf("ping after a cancelled call: %v", err)
	}
}

func TestConcurrentClientsAgainstOneManager(t *testing.T) {
	mgr := newFakeManager()
	mgr.subCap = 4
	sid, pid := seedSession(t, mgr)
	_, ep := newManagerServer(t, mgr, 16)

	const clients = 8
	var wg sync.WaitGroup
	errs := make(chan error, clients*8)
	stop := make(chan struct{})
	// Someone emitting output the whole time, so the event path runs
	// concurrently with every verb.
	var emitWG sync.WaitGroup
	emitWG.Add(1)
	go func() {
		defer emitWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			mgr.emit(sid, session.Event{Kind: session.EventPaneOutput, Session: sid, Pane: pid, Data: []byte("tick")})
			time.Sleep(time.Millisecond)
		}
	}()

	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cl, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: fmt.Sprintf("c%d", i)})
			if err != nil {
				errs <- err
				return
			}
			defer cl.Close()
			ra, err := cl.Attach(ctx, AttachRequest{SessionID: string(sid), Cols: 100 + i, Rows: 40 + i})
			if err != nil {
				errs <- err
				return
			}
			for j := 0; j < 10; j++ {
				if _, err := cl.WritePane(ctx, string(sid), string(pid), []byte("k"), false); err != nil {
					errs <- err
				}
				if _, err := cl.ListSessions(ctx); err != nil {
					errs <- err
				}
				if _, _, err := cl.ResizePane(ctx, string(sid), string(pid), 90+j, 30+j); err != nil {
					errs <- err
				}
			}
			if err := cl.Detach(ctx, ra.AttachID); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	emitWG.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent client: %v", err)
	}
	waitFor(t, "every subscription to go", func() bool { return mgr.subCount(sid) == 0 })
	if kills, closes := mgr.counters(); kills != 0 || closes != 0 {
		t.Fatalf("concurrent churn ended panes: kills=%d closes=%d", kills, closes)
	}
}

func TestShutdownVerbWithForceStopsTheDaemonAndNotThePanes(t *testing.T) {
	mgr := newFakeManager()
	sid, _ := seedSession(t, mgr)
	srv, ep := newManagerServer(t, mgr, 0)
	c := dialTest(t, ep)
	if _, err := c.Attach(context.Background(), AttachRequest{SessionID: string(sid), Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	if err := c.Shutdown(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	// The daemon stops accepting. (Closing the connections is Server.Shutdown's
	// job, which the harness calls on the way out; the verb's contract is that
	// the daemon goes away, and that it does so without touching a pane.)
	waitFor(t, "the daemon to stop listening", func() bool {
		dctx, dcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer dcancel()
		cl, err := Dial(dctx, ClientOptions{Endpoint: ep, Name: "after-shutdown"})
		if err == nil {
			_ = cl.Close()
			return false
		}
		return true
	})
	_ = srv
	if _, err := mgr.Get(context.Background(), sid); err != nil {
		t.Fatalf("a forced shutdown killed the session: %v", err)
	}
	if kills, closes := mgr.counters(); kills != 0 || closes != 0 {
		t.Fatalf("a forced shutdown ended panes: kills=%d closes=%d", kills, closes)
	}
}

func TestSnapshotBlobVersion(t *testing.T) {
	t.Parallel()
	if got := snapshotBlobVersion(nil); got != 0 {
		t.Errorf("empty blob = %d, want 0", got)
	}
	if got := snapshotBlobVersion([]byte("short")); got != 0 {
		t.Errorf("short blob = %d, want 0", got)
	}
	f := pane.NewFake(4, 2)
	t.Cleanup(func() { _ = f.Close() })
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := pane.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshotBlobVersion(enc); got != int(pane.SnapshotVersion) {
		t.Errorf("version = %d, want %d", got, pane.SnapshotVersion)
	}
}

func TestSplitOrientMapping(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   SplitDirection
		want layout.Orient
		bad  bool
	}{
		{SplitNone, 0, false},
		{SplitHorizontal, layout.Columns, false},
		{SplitVertical, layout.Rows, false},
		{"x", 0, true},
	} {
		got, err := splitOrient(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("%q: want an error", tc.in)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
}

func TestAwaitCallBoundsABlockingBackend(t *testing.T) {
	t.Parallel()
	// A pane that stopped draining its input must not park a handler forever.
	err := awaitCall(context.Background(), 20*time.Millisecond, func() error {
		time.Sleep(10 * time.Second)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "did not accept the write") {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := awaitCall(ctx, time.Minute, func() error { time.Sleep(time.Hour); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled awaitCall = %v", err)
	}
	if err := awaitCall(context.Background(), time.Second, func() error { return nil }); err != nil {
		t.Fatalf("a fast call returned %v", err)
	}
}

// peekAttachment returns a live attachment without removing it. In-package test
// access only; nothing outside the daemon may hold one.
func peekAttachment(s *Server, id string) *attachment {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	return s.attachments[id]
}

func TestTranslateCopiesTheManagersBuffer(t *testing.T) {
	t.Parallel()
	// session.Event.Data is valid only until the receiver returns from handling
	// it — the Manager may reuse the buffer — so the daemon must not queue a
	// reference to it.
	a := &attachment{session: "s1", h: &managerHandlers{log: quietLogger()}}
	scratch := []byte("hello")
	f, last := a.translate(session.Event{
		Kind: session.EventPaneOutput, Session: "s1", Pane: "p1", Data: scratch,
	})
	if f == nil || last {
		t.Fatalf("translate = %+v, %v", f, last)
	}
	copy(scratch, "XXXXX")
	var out PaneOutputEvent
	if err := UnmarshalPayload(f.Payload, &out); err != nil {
		t.Fatal(err)
	}
	if string(out.Data) != "hello" {
		t.Fatalf("queued data = %q; the daemon kept the Manager's buffer", out.Data)
	}
	if out.Seq != 1 {
		t.Fatalf("seq = %d", out.Seq)
	}
	// An unknown event kind is dropped, not guessed at.
	if f, _ := a.translate(session.Event{Kind: "who.knows", Session: "s1"}); f != nil {
		t.Fatalf("an unknown kind produced %+v", f)
	}
}
