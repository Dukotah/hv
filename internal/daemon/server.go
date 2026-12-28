package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dukotah/hv/internal/session"
)

// Handler answers one request.
//
// A handler receives a context that is cancelled when EITHER the connection goes
// away OR the server shuts down, whichever comes first. It returns a typed
// response payload (one of proto.go's *Response structs) or an error. An error
// of type *[Error] is sent verbatim; any other error becomes
// [CodeInternal] with its message, so a handler never has to construct an
// envelope.
//
// Handlers may be called concurrently, including concurrently for the same
// connection: a client may pipeline, and a slow pane.write must not block a
// session.list behind it.
type Handler func(ctx context.Context, conn *Conn, payload json.RawMessage) (any, error)

// Conn is one client connection, as seen by a handler.
//
// It is the handle a handler uses to push events, and the place attachment state
// lives. A handler MUST NOT retain a Conn past its own return except to store it
// in a subscriber set that is cleaned up on [Conn.Done].
type Conn struct {
	// ID is unique for the server's lifetime.
	ID string

	srv  *Server
	raw  net.Conn
	enc  *Encoder
	done chan struct{}

	// writeMu serialises a frame write together with its write deadline.
	// Setting the deadline outside the lock is a real stall: two concurrent
	// writers both arm a deadline, the first finishes and clears it, and the
	// second then writes with NO deadline at all — so a client that has stopped
	// draining parks that goroutine forever, which is exactly what SendEvent's
	// contract promises cannot happen.
	writeMu sync.Mutex

	mu        sync.Mutex
	hello     *HelloRequest
	attached  map[string]string // attachID -> sessionID
	closeOnce sync.Once

	// events is this connection's queue for [Server.Broadcast], drained by
	// one writer goroutine started on first use. Broadcast only ever
	// enqueues, without blocking: a client that has stopped reading costs its
	// own events (and, past the write deadline, its connection) and never
	// holds up the broadcaster or another client.
	eventsOnce sync.Once
	events     chan *Frame
	eventDrops atomic.Uint64
}

// writeFrame writes one frame under a bounded deadline, closing the connection
// if the write fails. It is the only place either side writes to c.raw.
func (c *Conn) writeFrame(f *Frame) error {
	c.writeMu.Lock()
	_ = c.raw.SetWriteDeadline(time.Now().Add(c.srv.writeTimeout()))
	err := c.enc.Encode(f)
	_ = c.raw.SetWriteDeadline(time.Time{})
	c.writeMu.Unlock()
	if err != nil {
		c.close()
	}
	return err
}

// Hello returns the handshake the client sent, or nil before the handshake.
func (c *Conn) Hello() *HelloRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hello == nil {
		return nil
	}
	h := *c.hello
	return &h
}

// Done is closed when the connection is gone. A subscriber set keyed by Conn
// must watch it; a client that is SIGKILLed never sends a detach.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Attachments returns a copy of this connection's attachID -> sessionID map.
func (c *Conn) Attachments() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(c.attached))
	for k, v := range c.attached {
		out[k] = v
	}
	return out
}

// AddAttachment records an attachment. Called by the attach handler.
func (c *Conn) AddAttachment(attachID, sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.attached == nil {
		c.attached = map[string]string{}
	}
	c.attached[attachID] = sessionID
}

// RemoveAttachment drops an attachment and reports whether it existed.
func (c *Conn) RemoveAttachment(attachID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.attached[attachID]; !ok {
		return false
	}
	delete(c.attached, attachID)
	return true
}

// SendEvent pushes an event to this client. It is safe to call from any
// goroutine and never blocks indefinitely: a write deadline applies, and a
// client too slow to drain is disconnected rather than allowed to back up the
// daemon. Starving one client must never stall another.
func (c *Conn) SendEvent(kind EventKind, payload any) error {
	raw, err := MarshalPayload(payload)
	if err != nil {
		return err
	}
	return c.writeFrame(&Frame{Proto: ProtoVersion, Type: FrameEvent, Event: kind, Payload: raw})
}

// enqueueEvent queues a broadcast frame for this connection, or counts it as
// dropped when the queue is full. It never blocks.
func (c *Conn) enqueueEvent(f *Frame) {
	c.eventsOnce.Do(func() {
		n := c.srv.opts.EventQueue
		if n <= 0 {
			n = defaultEventQueue
		}
		c.events = make(chan *Frame, n)
		go c.eventWriter()
	})
	select {
	case <-c.done:
	case c.events <- f:
	default:
		c.eventDrops.Add(1)
	}
}

// eventWriter writes this connection's broadcast events. Each write is bounded
// by the server's write deadline, and a write that misses it closes the
// connection: the client is dropped, and resyncs when it reconnects.
func (c *Conn) eventWriter() {
	t := time.NewTicker(resyncFlush)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case f := <-c.events:
			if !c.flushEventDrops() {
				return
			}
			if err := c.writeFrame(f); err != nil {
				return
			}
		case <-t.C:
			if !c.flushEventDrops() {
				return
			}
		}
	}
}

// flushEventDrops tells the client that broadcast events were dropped for it.
// The resync names no session: the queue is per connection, so every session
// the client follows is suspect. It reports false when the connection is gone.
func (c *Conn) flushEventDrops() bool {
	n := c.eventDrops.Swap(0)
	if n == 0 {
		return true
	}
	c.srv.log.Debug("hv daemon: dropped broadcast events for a slow client", "conn", c.ID, "dropped", n)
	if err := c.SendEvent(EventResync, &ResyncEvent{
		Dropped: n,
		Reason:  "the daemon dropped events for this client; repaint from snapshot.fetch",
	}); err != nil {
		c.eventDrops.Add(n)
		return false
	}
	return true
}

func (c *Conn) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.raw.Close()
	})
}

// ServerOptions configures a [Server].
type ServerOptions struct {
	// Transport defaults to [DefaultTransport].
	Transport Transport
	// Endpoint defaults to [DefaultEndpoint].
	Endpoint Endpoint
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// WriteTimeout bounds one frame write to one client. Default 5s.
	WriteTimeout time.Duration
	// HandshakeTimeout bounds how long a connection may stay silent before
	// sending its hello. Default 10s. A connection that never speaks is almost
	// always a port scan or a wedged client; either way it must not accumulate.
	HandshakeTimeout time.Duration
	// Version is reported in the handshake response.
	Version string
	// Manager is what the pane and session verbs are served from. When it is
	// set, [NewServer] registers the whole handler set against it with
	// [RegisterManagerHandlers]; when it is nil the server is what Phase 2a
	// shipped, a transport with no panes behind it, and every pane and session
	// verb answers [CodeUnimplemented].
	//
	// The server does NOT own the Manager and never closes it: a pane outlives
	// its clients and the server is just another client. Whoever constructed
	// the Manager decides when it stops.
	Manager session.Manager
	// Upgrader, when set, is how [VerbDaemonUpgrade] replaces this daemon's
	// process image without restarting the panes in it. When it is nil the
	// verb answers [CodeUnimplemented] and says to restart by hand; the server
	// never upgrades itself on its own initiative.
	Upgrader Upgrader
	// EventQueue is how many events one ATTACHMENT may have in flight toward
	// its socket before the daemon starts dropping them and telling the client
	// to repaint ([EventResync]). Default 256.
	//
	// It must be bounded and the enqueue must not block, because the
	// alternative is backpressure that runs all the way to a pane's PTY: one
	// wedged client would freeze the user's agent. See [session.Manager]'s
	// Subscribe contract.
	EventQueue int
	// Record configures recording panes to files (record.go). Nothing is
	// recorded unless a client asks, or Record.All is set.
	Record RecordOptions
	// Now is injectable for tests.
	Now func() time.Time
}

// Server is the daemon's request loop.
//
// It owns the listener and the connections, and NOTHING else: sessions and panes
// live behind handlers that later lanes register. That split is deliberate — it
// is what let this lane land before 2b/2c/2d exist, and it is why the server is
// fully testable with no PTY in sight.
type Server struct {
	opts  ServerOptions
	log   *slog.Logger
	start time.Time

	mu       sync.RWMutex
	handlers map[Verb]Handler
	ln       net.Listener
	conns    map[*Conn]struct{}
	closed   bool
	// bound records that THIS server created the endpoint. Only the server that
	// bound a socket may unlink it: a start that lost the single-instance race
	// (ErrAlreadyRunning) must leave the winner's socket alone, and its caller
	// still calls Shutdown on the way out.
	bound bool

	connSeq   atomic.Uint64
	attachSeq atomic.Uint64

	// attachments is every live attachment, by attach ID, so detach can find
	// one by the ID it was given. Attachments are removed when they stop; they
	// hold no pane and dropping one never ends a process.
	attachMu    sync.Mutex
	attachments map[string]*attachment
	wg          sync.WaitGroup
	shutdown    chan struct{}
	shutOnce    sync.Once

	// SessionCount, when set, reports how many sessions exist. The server uses
	// it for the ping response and for refusing a non-forced shutdown; it is a
	// function rather than a field so the server never holds session state.
	SessionCount func() int

	// held is when each pane entered its agent state, as the daemon's watcher
	// has seen it (heldstates.go). In memory only.
	held heldStates

	// coal merges change-only broadcast events (coalesce.go).
	coal *coalescer

	// rec is the panes being recorded (record.go).
	rec recordings
	// workspaces reports whether the wired Manager implements session.Workspacer.
	workspaces bool
}

// NewServer returns a server. It does not bind anything; call [Server.Listen].
func NewServer(opts ServerOptions) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = 5 * time.Second
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = 10 * time.Second
	}
	if opts.Transport == nil {
		opts.Transport = DefaultTransport()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{
		opts:        opts,
		log:         opts.Logger,
		start:       opts.Now(),
		handlers:    map[Verb]Handler{},
		conns:       map[*Conn]struct{}{},
		attachments: map[string]*attachment{},
		shutdown:    make(chan struct{}),
	}
	s.coal = newCoalescer(CoalesceWindow, opts.Now, nil, s.fanout)
	s.registerBuiltins()
	if opts.Manager != nil {
		RegisterManagerHandlers(s, opts.Manager)
	}
	return s
}

// addAttachment records a live attachment.
func (s *Server) addAttachment(a *attachment) {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	s.attachments[a.id] = a
}

// takeAttachment removes an attachment and returns it, or nil if it is already
// gone. Removing an attachment never touches a pane.
func (s *Server) takeAttachment(id string) *attachment {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	a := s.attachments[id]
	delete(s.attachments, id)
	return a
}

func (s *Server) writeTimeout() time.Duration { return s.opts.WriteTimeout }

// Handle registers a handler for a verb. It panics on an unknown verb or a
// double registration, because both are programming errors discovered at start
// and neither should be survivable at runtime.
func (s *Server) Handle(v Verb, h Handler) {
	if !KnownVerb(v) {
		panic(fmt.Sprintf("daemon: Handle(%q): not in the verb table", v))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.handlers[v]; dup {
		panic(fmt.Sprintf("daemon: Handle(%q): already registered", v))
	}
	s.handlers[v] = h
}

// Replace registers a handler for a verb, overriding any existing one. Tests
// and cmd/hv use it; ordinary wiring should prefer [Server.Handle].
func (s *Server) Replace(v Verb, h Handler) {
	if !KnownVerb(v) {
		panic(fmt.Sprintf("daemon: Replace(%q): not in the verb table", v))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[v] = h
}

// features is what hello advertises. Recording needs panes to record, and
// workspaces need a Manager that implements [session.Workspacer].
func (s *Server) features() []string {
	f := []string{FeaturePaneInput, FeatureSplitRatio}
	if s.rec.manager() != nil {
		f = append(f, FeatureRecord)
	}
	s.mu.RLock()
	ws := s.workspaces
	s.mu.RUnlock()
	if ws {
		f = append(f, FeatureWorkspaces)
	}
	return f
}

func (s *Server) registerBuiltins() {
	s.handlers[VerbHello] = func(_ context.Context, c *Conn, _ json.RawMessage) (any, error) {
		return &HelloResponse{
			Proto:         ProtoVersion,
			ServerVersion: s.opts.Version,
			PID:           serverPID(),
			StartedAt:     s.start,
			Features:      s.features(),
		}, nil
	}
	s.handlers[VerbPing] = func(_ context.Context, _ *Conn, _ json.RawMessage) (any, error) {
		n := 0
		if s.SessionCount != nil {
			n = s.SessionCount()
		}
		return &PingResponse{ServerTime: s.opts.Now(), Sessions: n}, nil
	}
	s.handlers[VerbShutdown] = func(_ context.Context, _ *Conn, payload json.RawMessage) (any, error) {
		var req ShutdownRequest
		if err := UnmarshalPayload(payload, &req); err != nil {
			return nil, &Error{Code: CodeBadRequest, Message: err.Error()}
		}
		if !req.Force && s.SessionCount != nil && s.SessionCount() > 0 {
			return nil, &Error{Code: CodeBadRequest, Message: "sessions are still alive; pass -f (hv kill-daemon -f) to shut down anyway"}
		}
		// Answer first, then stop: the response must reach the client.
		go func() {
			time.Sleep(10 * time.Millisecond)
			s.triggerShutdown()
		}()
		return &ShutdownResponse{Accepted: true}, nil
	}
}

// Endpoint returns the endpoint the server is bound to, or its configured one.
func (s *Server) Endpoint() Endpoint { return s.opts.Endpoint }

// Listen binds the transport. It resolves [DefaultEndpoint] when none was set,
// and surfaces [ErrAlreadyRunning] when another daemon owns the endpoint.
func (s *Server) Listen(ctx context.Context) error {
	if s.opts.Endpoint.Addr == "" {
		ep, err := DefaultEndpoint()
		if err != nil {
			return err
		}
		s.opts.Endpoint = ep
	}
	ln, err := s.opts.Transport.Listen(ctx, s.opts.Endpoint)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ln = ln
	s.bound = true
	s.mu.Unlock()
	return nil
}

// Serve accepts connections until ctx is cancelled or [Server.Shutdown] is
// called. It calls [Server.Listen] if that has not happened yet, and returns nil
// on a graceful stop.
func (s *Server) Serve(ctx context.Context) error {
	s.mu.RLock()
	ln := s.ln
	s.mu.RUnlock()
	if ln == nil {
		if err := s.Listen(ctx); err != nil {
			return err
		}
		s.mu.RLock()
		ln = s.ln
		s.mu.RUnlock()
	}
	// Only a daemon that won the endpoint records: one that lost the race
	// has returned above.
	go s.recordExisting()

	// One goroutine turns "ctx is done" into "the listener is closed", which is
	// the only way to unblock Accept.
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-s.shutdown:
		case <-stop:
			return
		}
		s.triggerShutdown()
		_ = ln.Close()
	}()
	defer close(stop)

	// Several accept loops, not one. On Windows a pipe instance only exists
	// while an Accept is pending, and a CLIENT there reads the pipe's owner
	// before it trusts it — a read that has to open the pipe, consuming the
	// pending instance and occupying it until the handshake times out. With a
	// single accept loop that query starves the dial that follows it, which is
	// how `hv ls` came to fail with "All pipe instances are busy" directly
	// after `hv new` worked. A backlog also means two consoles attaching at the
	// same moment do not queue behind each other.
	// The workers get their OWN WaitGroup. s.wg belongs to connection handlers
	// and Shutdown waits on it, so an Add here would be an Add racing a Wait —
	// which is not a style point, it is the one documented way to misuse a
	// WaitGroup, and the race detector caught it immediately.
	var workers sync.WaitGroup
	errs := make(chan error, acceptWorkers)
	for i := 0; i < acceptWorkers; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			errs <- s.acceptLoop(ctx, ln)
		}()
	}
	// The first worker to stop decides the outcome. Closing the listener then
	// unblocks the rest: without it, a worker that stopped on a hard accept
	// error while the listener was still open would leave Serve waiting on
	// siblings that are still parked in Accept.
	err := <-errs
	_ = ln.Close()
	workers.Wait()
	return err
}

// acceptWorkers is how many Accepts are kept pending at once. Four is well
// above the one phantom connection a client's owner check can cost and well
// below anything that would hold meaningful resources.
const acceptWorkers = 4

// acceptLoop is one accept worker. Several run concurrently; everything they
// touch on the Server is already mutex-guarded.
func (s *Server) acceptLoop(ctx context.Context, ln net.Listener) error {
	for {
		raw, err := ln.Accept()
		if err != nil {
			select {
			case <-s.shutdown:
				return nil
			default:
			}
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return fmt.Errorf("daemon: accept: %w", err)
		}
		c := &Conn{
			ID:   fmt.Sprintf("c%d", s.connSeq.Add(1)),
			srv:  s,
			raw:  raw,
			enc:  NewEncoder(raw),
			done: make(chan struct{}),
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = raw.Close()
			continue
		}
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveConn(ctx, c)
		}()
	}
}

// Conns returns the live connections. Used by broadcast fan-out in later lanes.
func (s *Server) Conns() []*Conn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Conn, 0, len(s.conns))
	for c := range s.conns {
		out = append(out, c)
	}
	return out
}

// Broadcast sends an event to every connection attached to sessionID. An empty
// sessionID sends to every connection.
//
// It never blocks on a client. Each connection has its own bounded queue and
// writer; a client that cannot keep up has events dropped and is told to
// resync, and one that stops reading past the write deadline is disconnected.
// One wedged client may not stop the others hearing about a blocked agent.
//
// Change-only kinds ([EventPaneState], [EventLayout]) are coalesced per pane
// (layout: per session) over [CoalesceWindow]; see coalesce.go for the exact
// rules. Every other kind goes out at once and in order.
func (s *Server) Broadcast(sessionID string, kind EventKind, payload any) {
	s.coal.submit(sessionID, kind, payload)
}

// fanout queues one event for every matching connection. It is the
// coalescer's emit and must not block: it runs under the coalescer's lock.
func (s *Server) fanout(sessionID string, kind EventKind, payload any) {
	raw, err := MarshalPayload(payload)
	if err != nil {
		s.log.Debug("hv daemon: marshalling a broadcast failed", "kind", string(kind), "err", err)
		return
	}
	for _, c := range s.Conns() {
		if sessionID != "" {
			match := false
			for _, sid := range c.Attachments() {
				if sid == sessionID {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		c.enqueueEvent(&Frame{Proto: ProtoVersion, Type: FrameEvent, Event: kind, Payload: raw})
	}
}

func (s *Server) serveConn(parent context.Context, c *Conn) {
	// Per-connection context: cancelled when the connection closes or the server
	// shuts down. Handlers get this, so a long operation stops when its client
	// walks away.
	ctx, cancel := context.WithCancel(parent)

	// Defer order matters and is the subtle part of this function. On return we
	// must (1) close the connection and cancel the handler context, and only
	// then (2) wait for in-flight handlers — otherwise a handler blocked on
	// ctx.Done() waits for a cancellation that the wait itself is preventing.
	// Defers run LIFO, so inflight.Wait() is registered FIRST to run LAST.
	var inflight sync.WaitGroup
	defer inflight.Wait()
	defer cancel()
	defer func() {
		c.close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()

	// The watcher cancels handler contexts when the client goes away or the
	// daemon starts shutting down. It deliberately does NOT close the connection
	// on shutdown: Shutdown still has a going-away event to deliver, and closing
	// here would race it away.
	go func() {
		select {
		case <-c.done:
		case <-s.shutdown:
		case <-ctx.Done():
		}
		cancel()
	}()

	dec := NewDecoder(c.raw)
	_ = c.raw.SetReadDeadline(time.Now().Add(s.opts.HandshakeTimeout))

	for {
		f, err := dec.Decode()
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				s.log.Debug("hv daemon: connection read ended", "conn", c.ID, "err", err)
			}
			return
		}
		if f.Type != FrameRequest {
			s.fail(c, f.ID, f.Verb, CodeBadRequest, "only request frames may be sent to the daemon")
			continue
		}
		if f.Proto != ProtoVersion {
			s.fail(c, f.ID, f.Verb, CodeProtoMismatch,
				fmt.Sprintf("client speaks protocol %d, this daemon speaks %d; upgrade whichever is older", f.Proto, ProtoVersion))
			// A version mismatch is unrecoverable by definition: every later
			// frame would be mis-parsed. Close rather than keep arguing.
			return
		}
		if c.Hello() == nil {
			if f.Verb != VerbHello {
				s.fail(c, f.ID, f.Verb, CodeNoHandshake, "the first request on a connection must be hello")
				return
			}
			var h HelloRequest
			if err := UnmarshalPayload(f.Payload, &h); err != nil {
				s.fail(c, f.ID, f.Verb, CodeBadRequest, err.Error())
				return
			}
			if h.Proto != ProtoVersion {
				s.fail(c, f.ID, f.Verb, CodeProtoMismatch,
					fmt.Sprintf("client speaks protocol %d, this daemon speaks %d; upgrade whichever is older", h.Proto, ProtoVersion))
				return
			}
			c.mu.Lock()
			c.hello = &h
			c.mu.Unlock()
			// Handshake done: no more idle deadline, since a client may legitimately
			// sit attached and silent for hours.
			_ = c.raw.SetReadDeadline(time.Time{})
		}

		select {
		case <-s.shutdown:
			s.fail(c, f.ID, f.Verb, CodeShuttingDown, "the daemon is shutting down")
			return
		default:
		}

		if !KnownVerb(f.Verb) {
			s.fail(c, f.ID, f.Verb, CodeUnknownVerb, fmt.Sprintf("no such verb %q", f.Verb))
			continue
		}
		s.mu.RLock()
		h := s.handlers[f.Verb]
		s.mu.RUnlock()
		if h == nil {
			s.fail(c, f.ID, f.Verb, CodeUnimplemented,
				fmt.Sprintf("verb %q is defined but has no handler in this build", f.Verb))
			continue
		}

		inflight.Add(1)
		go func(f *Frame, h Handler) {
			defer inflight.Done()
			s.dispatch(ctx, c, f, h)
		}(f, h)
	}
}

func (s *Server) dispatch(ctx context.Context, c *Conn, f *Frame, h Handler) {
	defer func() {
		if r := recover(); r != nil {
			// A panicking handler must not take the daemon with it: it owns the
			// user's live agent sessions.
			s.log.Error("hv daemon: handler panicked", "verb", f.Verb, "panic", r)
			s.fail(c, f.ID, f.Verb, CodeInternal, "handler panicked")
		}
	}()
	resp, err := h(ctx, c, f.Payload)
	if err != nil {
		var pe *Error
		if errors.As(err, &pe) {
			s.fail(c, f.ID, f.Verb, pe.Code, pe.Message)
			return
		}
		s.fail(c, f.ID, f.Verb, CodeInternal, err.Error())
		return
	}
	raw, merr := MarshalPayload(resp)
	if merr != nil {
		s.fail(c, f.ID, f.Verb, CodeInternal, merr.Error())
		return
	}
	s.send(c, &Frame{Proto: ProtoVersion, Type: FrameResponse, ID: f.ID, Verb: f.Verb, OK: true, Payload: raw})
}

func (s *Server) fail(c *Conn, id string, v Verb, code, msg string) {
	s.send(c, &Frame{
		Proto: ProtoVersion, Type: FrameResponse, ID: id, Verb: v,
		OK: false, Error: &Error{Code: code, Message: msg},
	})
}

func (s *Server) send(c *Conn, f *Frame) { _ = c.writeFrame(f) }

func (s *Server) triggerShutdown() {
	s.shutOnce.Do(func() { close(s.shutdown) })
}

// Shutdown stops the server gracefully, in this order: stop accepting, tell
// every connected client the daemon is going away, close the connections, wait
// for in-flight handlers until ctx expires, remove the socket.
//
// The going-away event is sent BEFORE the connections close, so a client learns
// why its connection ended and stops retrying. A request still in flight at
// that moment loses its response and the client sees "connection ended during
// <verb>"; that is deliberate, because the alternative is waiting on a handler
// whose client may never read the answer.
//
// Shutdown never kills a pane. A pane outliving its clients is the entire
// premise of having a daemon; whoever owns panes decides whether a daemon stop
// ends them, and this lane does not own panes.
//
// Shutdown is idempotent and safe to call without Serve.
func (s *Server) Shutdown(ctx context.Context) error {
	s.triggerShutdown()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	// Nothing is held past shutdown. What was held is queued now; whether it
	// is written before the going-away event below is not promised, since
	// the client is about to lose the connection either way.
	s.coal.close()
	// Recordings are closed, each with a marker saying why, before the panes
	// they record are (the daemon's caller kills those after Shutdown).
	s.stopAllRecordings("the hv daemon stopped")
	conns := s.Conns()
	for _, c := range conns {
		_ = c.SendEvent(EventShuttingDown, &ShuttingDownEvent{Reason: "daemon shutting down"})
	}
	for _, c := range conns {
		c.close()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	s.cleanupEndpoint()
	return err
}

// cleanupEndpoint removes a unix socket we created. It is a no-op where the
// endpoint is not a filesystem object, and — critically — a no-op when this
// server never bound the endpoint. Unlinking unconditionally would mean a
// daemon that failed to start with [ErrAlreadyRunning] deletes the LIVE
// daemon's socket on its way out, leaving a running daemon that nothing can
// dial.
func (s *Server) cleanupEndpoint() {
	s.mu.RLock()
	bound := s.bound
	s.mu.RUnlock()
	if !bound {
		return
	}
	removeEndpoint(s.opts.Endpoint)
}
