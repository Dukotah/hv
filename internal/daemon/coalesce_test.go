package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// fakeClock is an injected clock for the coalescer: time only moves when a
// test says so, and timers fire only from Advance.
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	at      time.Time
	d       time.Duration
	f       func()
	stopped bool
	fired   bool
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &fakeTimer{at: c.t.Add(d), d: d, f: f}
	c.timers = append(c.timers, tm)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !tm.stopped && !tm.fired
		tm.stopped = true
		return was
	}
}

// armed returns the durations of timers that are neither stopped nor fired.
func (c *fakeClock) armed() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, tm := range c.timers {
		if !tm.stopped && !tm.fired {
			out = append(out, tm.d)
		}
	}
	return out
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	var due []func()
	for _, tm := range c.timers {
		if !tm.stopped && !tm.fired && !tm.at.After(c.t) {
			tm.fired = true
			due = append(due, tm.f)
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

type emitted struct {
	session string
	kind    EventKind
	payload any
}

type recorder struct {
	mu  sync.Mutex
	got []emitted
}

func (r *recorder) emit(sid string, kind EventKind, payload any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, emitted{sid, kind, payload})
}

func (r *recorder) list() []emitted {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]emitted(nil), r.got...)
}

// describe renders an emitted event as "session/pane:state" or "session:kind".
func describe(e emitted) string {
	switch p := e.payload.(type) {
	case *PaneStateEvent:
		return fmt.Sprintf("%s/%s:%s", e.session, p.PaneID, p.State)
	case *PaneOutputEvent:
		return fmt.Sprintf("%s/%s:out%d", e.session, p.PaneID, p.Seq)
	}
	return fmt.Sprintf("%s:%s", e.session, e.kind)
}

func describeAll(es []emitted) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = describe(e)
	}
	return out
}

func newTestCoalescer() (*coalescer, *fakeClock, *recorder) {
	clk, rec := newFakeClock(), &recorder{}
	return newCoalescer(CoalesceWindow, clk.Now, clk.AfterFunc, rec.emit), clk, rec
}

func st(sid, pane string, s fleet.State) *PaneStateEvent {
	return &PaneStateEvent{SessionID: sid, PaneID: pane, State: s}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCoalesceBurstCollapsesToFirstAndLatest(t *testing.T) {
	c, clk, rec := newTestCoalescer()
	for i := 0; i < 1000; i++ {
		s := fleet.StateWorking
		if i == 999 {
			s = fleet.StateIdle
		}
		c.submit("s1", EventPaneState, st("s1", "p1", s))
	}
	if got := describeAll(rec.list()); !equalStrings(got, []string{"s1/p1:working"}) {
		t.Fatalf("before the window closes: %v", got)
	}
	if a := clk.armed(); len(a) != 1 || a[0] != CoalesceWindow {
		t.Fatalf("armed flush timers = %v, want one of %v", a, CoalesceWindow)
	}
	clk.Advance(CoalesceWindow)
	want := []string{"s1/p1:working", "s1/p1:idle"}
	if got := describeAll(rec.list()); !equalStrings(got, want) {
		t.Fatalf("after the window: %v, want %v", got, want)
	}
}

func TestCoalesceSustainedStormIsBoundedPerWindow(t *testing.T) {
	// 1,000 events spread over one second: at most one per window plus the
	// leading edge, and the last one is the last state.
	c, clk, rec := newTestCoalescer()
	for i := 0; i < 1000; i++ {
		c.submit("s1", EventPaneState, &PaneStateEvent{SessionID: "s1", PaneID: "p1", State: fleet.StateWorking, Reason: fmt.Sprint(i)})
		clk.Advance(time.Millisecond)
	}
	clk.Advance(CoalesceWindow)
	got := rec.list()
	limit := int(time.Second/CoalesceWindow) + 2
	if len(got) > limit {
		t.Fatalf("%d events sent for a 1s storm, want at most %d", len(got), limit)
	}
	if last := got[len(got)-1].payload.(*PaneStateEvent); last.Reason != "999" {
		t.Fatalf("last event sent = %+v, want the 999th", last)
	}
}

func TestCoalesceLoneEventHasNoLatency(t *testing.T) {
	c, clk, rec := newTestCoalescer()
	c.submit("s1", EventPaneState, st("s1", "p1", fleet.StateWorking))
	if len(rec.list()) != 1 {
		t.Fatal("a lone event was held")
	}
	// A quiet spell later, the next one is a leading edge again.
	clk.Advance(CoalesceWindow)
	c.submit("s1", EventPaneState, st("s1", "p1", fleet.StateIdle))
	if len(rec.list()) != 2 {
		t.Fatal("the first event after a quiet window was held")
	}
	if a := clk.armed(); len(a) != 0 {
		t.Fatalf("timers armed with nothing held: %v", a)
	}
}

func TestCoalesceNeedsInputIsNeverHeld(t *testing.T) {
	c, _, rec := newTestCoalescer()
	c.submit("s1", EventPaneState, st("s1", "p1", fleet.StateWorking))
	c.submit("s1", EventPaneState, st("s1", "p1", fleet.StateIdle)) // held
	c.submit("s2", EventPaneState, st("s2", "p9", fleet.StateWorking))
	c.submit("s2", EventPaneState, st("s2", "p9", fleet.StateIdle)) // held
	// Inside every window, with no time passing: sent at once, after what was
	// held before it.
	c.submit("s1", EventPaneState, st("s1", "p1", fleet.StateNeedsInput))
	// s2's leading edge flushed s1's held idle first, so nothing overtook it.
	want := []string{"s1/p1:working", "s1/p1:idle", "s2/p9:working", "s2/p9:idle", "s1/p1:needs_input"}
	if got := describeAll(rec.list()); !equalStrings(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// A repeat of needs_input is not a transition and may be merged.
	c.submit("s1", EventPaneState, st("s1", "p1", fleet.StateNeedsInput))
	if n := len(rec.list()); n != len(want) {
		t.Fatalf("a repeated needs_input was sent at once (%d events)", n)
	}
}

func TestCoalesceKeepsOrderAcrossSessions(t *testing.T) {
	c, clk, rec := newTestCoalescer()
	c.submit("A", EventPaneState, st("A", "p", fleet.StateWorking)) // lead
	c.submit("B", EventPaneState, st("B", "p", fleet.StateWorking)) // lead
	c.submit("A", EventPaneState, st("A", "p", fleet.StateIdle))    // held, slot 1
	c.submit("B", EventPaneState, st("B", "p", fleet.StateIdle))    // held, slot 2
	c.submit("A", EventPaneState, st("A", "p", fleet.StateDone))    // replaces A's held, keeps slot 1
	// A session that was quiet: its leading edge must not overtake what
	// arrived before it.
	c.submit("C", EventPaneState, st("C", "p", fleet.StateWorking))
	want := []string{"A/p:working", "B/p:working", "A/p:done", "B/p:idle", "C/p:working"}
	if got := describeAll(rec.list()); !equalStrings(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	clk.Advance(CoalesceWindow)
	if got := describeAll(rec.list()); !equalStrings(got, want) {
		t.Fatalf("a flush with nothing held sent %v", got[len(want):])
	}
}

func TestCoalesceKeysByPane(t *testing.T) {
	c, clk, rec := newTestCoalescer()
	c.submit("s", EventPaneState, st("s", "p1", fleet.StateWorking))
	c.submit("s", EventPaneState, st("s", "p2", fleet.StateWorking))
	c.submit("s", EventPaneState, st("s", "p1", fleet.StateIdle))
	c.submit("s", EventPaneState, st("s", "p2", fleet.StateDone))
	clk.Advance(CoalesceWindow)
	want := []string{"s/p1:working", "s/p2:working", "s/p1:idle", "s/p2:done"}
	if got := describeAll(rec.list()); !equalStrings(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCoalesceNeverMergesOrderedKinds(t *testing.T) {
	c, _, rec := newTestCoalescer()
	c.submit("s", EventPaneState, st("s", "p", fleet.StateWorking)) // lead
	c.submit("s", EventPaneState, st("s", "p", fleet.StateIdle))    // held
	for i := uint64(1); i <= 100; i++ {
		c.submit("s", EventPaneOutput, &PaneOutputEvent{SessionID: "s", PaneID: "p", Seq: i})
	}
	c.submit("s", EventPaneExit, &PaneExitEvent{SessionID: "s", PaneID: "p"})
	got := describeAll(rec.list())
	if len(got) != 103 {
		t.Fatalf("%d events, want 103 (2 states + 100 outputs + exit)", len(got))
	}
	// The held state goes out before the output that came after it.
	if got[1] != "s/p:idle" || got[2] != "s/p:out1" || got[101] != "s/p:out100" || got[102] != "s:pane.exit" {
		t.Fatalf("order broken: %v ... %v", got[:3], got[100:])
	}
}

func TestCoalesceLayoutPerSession(t *testing.T) {
	c, clk, rec := newTestCoalescer()
	for i := 0; i < 200; i++ {
		c.submit("s", EventLayout, &LayoutEvent{SessionID: "s", PaneID: fmt.Sprint(i % 3)})
	}
	clk.Advance(CoalesceWindow)
	got := rec.list()
	if len(got) != 2 {
		t.Fatalf("%d layout events for a 200-event drag, want 2", len(got))
	}
	if p := got[1].payload.(*LayoutEvent); p.PaneID != "1" { // 199 % 3
		t.Fatalf("last layout = %+v", p)
	}
}

func TestCoalesceCloseFlushesAndStopsHolding(t *testing.T) {
	c, _, rec := newTestCoalescer()
	c.submit("s", EventPaneState, st("s", "p", fleet.StateWorking))
	c.submit("s", EventPaneState, st("s", "p", fleet.StateIdle))
	c.close()
	c.submit("s", EventPaneState, st("s", "p", fleet.StateDone))
	want := []string{"s/p:working", "s/p:idle", "s/p:done"}
	if got := describeAll(rec.list()); !equalStrings(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCoalesceForgetsClosedSessionsAndSweeps(t *testing.T) {
	c, clk, _ := newTestCoalescer()
	c.submit("s", EventPaneState, st("s", "p", fleet.StateWorking))
	c.submit("s", EventSessionClosed, &SessionClosedEvent{SessionID: "s"})
	c.mu.Lock()
	n := len(c.quietUntil) + len(c.lastState)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("closed session still has %d records", n)
	}
	for i := 0; i < coalesceSweepAt+10; i++ {
		c.submit("s", EventPaneState, st("s", fmt.Sprint(i), fleet.StateWorking))
	}
	clk.Advance(2 * CoalesceWindow)
	c.submit("x", EventPaneState, st("x", "p", fleet.StateWorking))
	c.mu.Lock()
	n = len(c.quietUntil)
	c.mu.Unlock()
	if n > 1 {
		t.Fatalf("%d window records survived a sweep", n)
	}
}

// --- through the server and a real socket ---------------------------------

// newCoalescingTestServer is newTestServer with an attach handler and the
// coalescer on an injected clock.
func newCoalescingTestServer(t *testing.T, opts func(*ServerOptions)) (*Server, Endpoint, *fakeClock) {
	t.Helper()
	ep := testEndpoint(t)
	o := ServerOptions{
		Transport:        DefaultTransport(),
		Endpoint:         ep,
		Logger:           quietLogger(),
		Version:          "test",
		HandshakeTimeout: 2 * time.Second,
	}
	if opts != nil {
		opts(&o)
	}
	srv := NewServer(o)
	clk := newFakeClock()
	srv.coal = newCoalescer(CoalesceWindow, clk.Now, clk.AfterFunc, srv.fanout)
	srv.Handle(VerbAttach, func(_ context.Context, conn *Conn, payload json.RawMessage) (any, error) {
		var req AttachRequest
		if err := UnmarshalPayload(payload, &req); err != nil {
			return nil, &Error{Code: CodeBadRequest, Message: err.Error()}
		}
		conn.AddAttachment("a-"+conn.ID, req.SessionID)
		return &AttachResponse{AttachID: "a-" + conn.ID, Session: SessionInfo{ID: req.SessionID}}, nil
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
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("Serve did not return after shutdown")
		}
	})
	return srv, ep, clk
}

func TestBroadcastStormReachesClientBoundedAndFinal(t *testing.T) {
	srv, ep, clk := newCoalescingTestServer(t, nil)
	cl := dialTest(t, ep)
	if _, err := cl.Attach(context.Background(), AttachRequest{SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		srv.Broadcast("s1", EventPaneState, &PaneStateEvent{SessionID: "s1", PaneID: "p1", State: fleet.StateWorking, Reason: fmt.Sprint(i)})
	}
	clk.Advance(CoalesceWindow)

	var got []PaneStateEvent
	timeout := time.After(5 * time.Second)
	for len(got) == 0 || got[len(got)-1].Reason != "999" {
		select {
		case ev := <-cl.Events():
			var pe PaneStateEvent
			if err := UnmarshalPayload(ev.Payload, &pe); err != nil {
				t.Fatal(err)
			}
			got = append(got, pe)
		case <-timeout:
			t.Fatalf("never saw the final state; got %d events: %+v", len(got), got)
		}
	}
	if len(got) > 2 {
		t.Fatalf("client received %d events for a 1,000-event burst, want at most 2", len(got))
	}
	select {
	case ev := <-cl.Events():
		t.Fatalf("an event arrived after the final state: %q", ev.Kind)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestBroadcastNeverBlocksOnAStuckClient(t *testing.T) {
	const writeTimeout = 2 * time.Second
	srv, ep, _ := newCoalescingTestServer(t, func(o *ServerOptions) {
		o.WriteTimeout = writeTimeout
	})
	healthy := dialTest(t, ep)
	if _, err := healthy.Attach(context.Background(), AttachRequest{SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	// The healthy client reads as fast as it can, so its own buffer never
	// overflows; it reports the moment it hears the state.
	heard := make(chan struct{})
	go func() {
		for ev := range healthy.Events() {
			if ev.Kind == EventPaneState {
				close(heard)
				for range healthy.Events() {
				}
				return
			}
		}
	}()

	// The stuck client handshakes and attaches over a raw connection, then
	// never reads again.
	raw, err := DefaultTransport().Dial(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	enc, dec := NewEncoder(raw), NewDecoder(raw)
	for i, req := range []struct {
		verb    Verb
		payload any
	}{
		{VerbHello, &HelloRequest{Proto: ProtoVersion}},
		{VerbAttach, &AttachRequest{SessionID: "s"}},
	} {
		p, _ := MarshalPayload(req.payload)
		if err := enc.Encode(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: fmt.Sprint(i), Verb: req.verb, Payload: p}); err != nil {
			t.Fatal(err)
		}
		if f, err := dec.Decode(); err != nil || !f.OK {
			t.Fatalf("%s: %+v %v", req.verb, f, err)
		}
	}
	if n := len(srv.Conns()); n != 2 {
		t.Fatalf("%d connections, want 2", n)
	}

	// Enough output to fill the stuck client's socket buffers many times
	// over. Every Broadcast must return without waiting on that socket.
	// Before this change the first write that found the socket full parked
	// Broadcast for the whole write deadline.
	big := make([]byte, 32<<10)
	start := time.Now()
	for i := uint64(1); i <= 100; i++ {
		srv.Broadcast("s", EventPaneOutput, &PaneOutputEvent{SessionID: "s", PaneID: "p", Seq: i, Data: big})
	}
	srv.Broadcast("s", EventPaneState, &PaneStateEvent{SessionID: "s", PaneID: "p", State: fleet.StateNeedsInput})
	if d := time.Since(start); d >= writeTimeout {
		t.Fatalf("101 broadcasts took %v with a stuck client; Broadcast blocked on it", d)
	}

	select {
	case <-heard:
	case <-time.After(10 * time.Second):
		t.Fatal("the healthy client never heard the needs_input state")
	}

	// The stuck client is dropped once a write misses its deadline.
	until := time.Now().Add(10 * time.Second)
	for len(srv.Conns()) != 1 {
		if time.Now().After(until) {
			t.Fatalf("stuck client still connected: %d connections", len(srv.Conns()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// And the daemon still answers.
	if _, err := healthy.Ping(context.Background()); err != nil {
		t.Fatalf("ping after dropping a stuck client: %v", err)
	}
}

func TestBroadcastOverflowSendsResync(t *testing.T) {
	// Fill one connection's queue while its writer cannot make progress, and
	// check the drop is reported as a session-less resync once it can.
	srv := NewServer(ServerOptions{Logger: quietLogger(), EventQueue: 2, WriteTimeout: 2 * time.Second})
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := &Conn{ID: "c1", srv: srv, raw: a, enc: NewEncoder(a), done: make(chan struct{})}
	defer c.close()
	for i := 0; i < 50; i++ {
		c.enqueueEvent(&Frame{Proto: ProtoVersion, Type: FrameEvent, Event: EventPaneExit})
	}
	if c.eventDrops.Load() == 0 {
		t.Fatal("no drops counted for a queue of 2 that was sent 50 events")
	}
	dec := NewDecoder(b)
	sawResync := false
	for i := 0; i < 4 && !sawResync; i++ {
		_ = b.SetReadDeadline(time.Now().Add(3 * time.Second))
		f, err := dec.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if f.Event == EventResync {
			var r ResyncEvent
			if err := UnmarshalPayload(f.Payload, &r); err != nil {
				t.Fatal(err)
			}
			if r.SessionID != "" || r.Dropped == 0 {
				t.Fatalf("resync = %+v, want session-wide with a drop count", r)
			}
			sawResync = true
		}
	}
	if !sawResync {
		t.Fatal("dropped broadcast events were never reported with a resync")
	}
}
