package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dukotah/hv/internal/pane"
)

// ClientOptions configures a [Client].
type ClientOptions struct {
	// Transport defaults to [DefaultTransport].
	Transport Transport
	// Endpoint defaults to [DefaultEndpoint].
	Endpoint Endpoint
	// Name and Version identify this client in the handshake, for the daemon's logs.
	Name    string
	Version string
	// Notifies is sent in the handshake: see [HelloRequest.Notifies].
	Notifies bool
	// EventBuffer sizes the channel returned by [Client.Events]. Default 64.
	// When the buffer is full, events are DROPPED, oldest-arriving first, and
	// [Client.Dropped] counts them. Blocking instead would stall the read loop
	// and therefore every pending response, which is a worse failure than a
	// missed repaint — and a missed repaint is recoverable, because every output
	// event carries a sequence number and a snapshot fetch resyncs.
	EventBuffer int
	// CallTimeout bounds a single call when its context has no deadline.
	// Default 30s.
	CallTimeout time.Duration
}

// Client is a connection to the daemon.
//
// One Client is one connection, with one read loop, and is safe for concurrent
// use: [Client.Call] may be invoked from many goroutines, and responses are
// routed back by request ID.
type Client struct {
	opts ClientOptions
	conn net.Conn
	enc  *Encoder
	dec  *Decoder

	seq       atomic.Uint64
	events    chan Event
	dropped   atomic.Uint64
	delivered atomic.Uint64

	mu      sync.Mutex
	pending map[string]chan *Frame
	closed  bool
	err     error

	hello     HelloResponse
	done      chan struct{}
	closeOnce sync.Once
}

// Event is a server-pushed event, as a client sees it.
type Event struct {
	Kind    EventKind
	Payload json.RawMessage
}

// Dial connects and completes the handshake. A protocol mismatch is reported
// here, before any other call, as an *[Error] with code [CodeProtoMismatch].
func Dial(ctx context.Context, opts ClientOptions) (*Client, error) {
	if opts.Transport == nil {
		opts.Transport = DefaultTransport()
	}
	if opts.EventBuffer <= 0 {
		opts.EventBuffer = 64
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = 30 * time.Second
	}
	if opts.Endpoint.Addr == "" {
		ep, err := DefaultEndpoint()
		if err != nil {
			return nil, err
		}
		opts.Endpoint = ep
	}
	conn, err := opts.Transport.Dial(ctx, opts.Endpoint)
	if err != nil {
		return nil, err
	}
	c := &Client{
		opts:    opts,
		conn:    conn,
		enc:     NewEncoder(conn),
		dec:     NewDecoder(conn),
		events:  make(chan Event, opts.EventBuffer),
		pending: map[string]chan *Frame{},
		done:    make(chan struct{}),
	}
	go c.readLoop()

	var hello HelloResponse
	if err := c.Call(ctx, VerbHello, &HelloRequest{
		Proto:         ProtoVersion,
		ClientName:    opts.Name,
		ClientVersion: opts.Version,
		Notifies:      opts.Notifies,
	}, &hello); err != nil {
		_ = c.Close()
		return nil, err
	}
	c.hello = hello
	return c, nil
}

// Hello returns the daemon's handshake response.
func (c *Client) Hello() HelloResponse { return c.hello }

// Events returns the event stream. It is closed once the read loop has stopped,
// shortly after the connection ends; [Client.Done] is the synchronous signal.
func (c *Client) Events() <-chan Event { return c.events }

// Delivered returns how many events have been queued on [Client.Events] so far.
//
// Events and responses share one connection and are read in order, but they
// leave the read loop by different doors: a response wakes its caller at once,
// an event waits in a queue for whoever is draining it. So a caller holding a
// response cannot assume the events that preceded it on the wire have been
// seen yet. Delivered, read after the response, is the number its consumer
// must have handled before that is true.
func (c *Client) Delivered() uint64 { return c.delivered.Load() }

// Dropped returns how many events were discarded because the buffer was full.
// A non-zero value means the client must resync (fetch a snapshot), not that
// something is broken.
func (c *Client) Dropped() uint64 { return c.dropped.Load() }

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, or nil.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Call sends one request and decodes its response into out, which may be nil.
//
// It honours ctx: a cancelled context abandons the call immediately and the
// connection stays usable, because responses are routed by ID rather than by
// stream position.
func (c *Client) Call(ctx context.Context, verb Verb, req any, out any) error {
	if !KnownVerb(verb) {
		return fmt.Errorf("daemon: unknown verb %q", verb)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.CallTimeout)
		defer cancel()
	}
	raw, err := MarshalPayload(req)
	if err != nil {
		return err
	}
	id := fmt.Sprintf("r%d", c.seq.Add(1))
	reply := make(chan *Frame, 1)

	c.mu.Lock()
	if c.closed {
		cerr := c.err
		c.mu.Unlock()
		if cerr == nil {
			cerr = net.ErrClosed
		}
		return fmt.Errorf("daemon: client is closed: %w", cerr)
	}
	c.pending[id] = reply
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := c.enc.Encode(&Frame{Proto: ProtoVersion, Type: FrameRequest, ID: id, Verb: verb, Payload: raw}); err != nil {
		return fmt.Errorf("daemon: send %s: %w", verb, err)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		if e := c.Err(); e != nil {
			return fmt.Errorf("daemon: connection ended during %s: %w", verb, e)
		}
		return fmt.Errorf("daemon: connection ended during %s", verb)
	case f := <-reply:
		if !f.OK {
			if f.Error != nil {
				return f.Error
			}
			return &Error{Code: CodeInternal, Message: "daemon returned a failure with no error body"}
		}
		if out == nil {
			return nil
		}
		return UnmarshalPayload(f.Payload, out)
	}
}

func (c *Client) readLoop() {
	// The sender closes the channel, never [Client.Close]: closing a channel
	// that another goroutine is sending on is a "send on closed channel" panic,
	// and readLoop is the only sender. Close() makes Decode fail, readLoop
	// returns, and the close happens here.
	defer close(c.events)
	for {
		f, err := c.dec.Decode()
		if err != nil {
			c.finish(err)
			return
		}
		switch f.Type {
		case FrameEvent:
			select {
			case c.events <- Event{Kind: f.Event, Payload: f.Payload}:
				c.delivered.Add(1)
			default:
				c.dropped.Add(1)
			}
		case FrameResponse:
			c.mu.Lock()
			ch := c.pending[f.ID]
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- f:
				default:
				}
			}
		default:
			// A daemon never sends requests. Ignore rather than die.
		}
	}
}

func (c *Client) finish(err error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			c.err = err
		}
		c.mu.Unlock()
		_ = c.conn.Close()
		close(c.done)
	})
}

// Close ends the connection. Idempotent.
func (c *Client) Close() error {
	c.finish(nil)
	return nil
}

// ---------------------------------------------------------------------------
// Typed convenience wrappers. Later lanes should use these rather than Call, so
// a verb's payload type is checked at compile time at both ends.
// ---------------------------------------------------------------------------

// Ping probes the daemon.
func (c *Client) Ping(ctx context.Context) (PingResponse, error) {
	var out PingResponse
	return out, c.Call(ctx, VerbPing, &PingRequest{}, &out)
}

// CreateSession starts a session.
func (c *Client) CreateSession(ctx context.Context, req SessionCreateRequest) (SessionInfo, error) {
	var out SessionCreateResponse
	err := c.Call(ctx, VerbSessionCreate, &req, &out)
	return out.Session, err
}

// ListSessions lists sessions.
func (c *Client) ListSessions(ctx context.Context) ([]SessionInfo, error) {
	var out SessionListResponse
	err := c.Call(ctx, VerbSessionList, &SessionListRequest{}, &out)
	return out.Sessions, err
}

// KillSession ends a session.
func (c *Client) KillSession(ctx context.Context, id string, force bool) error {
	var out SessionKillResponse
	return c.Call(ctx, VerbSessionKill, &SessionKillRequest{ID: id, Force: force}, &out)
}

// Workspace manages named workspaces within one session. A daemon without
// [FeatureWorkspaces] answers [CodeUnknownVerb] or [CodeUnimplemented].
func (c *Client) Workspace(ctx context.Context, req SessionWorkspaceRequest) (SessionInfo, error) {
	var out SessionWorkspaceResponse
	err := c.Call(ctx, VerbSessionWorkspace, &req, &out)
	return out.Session, err
}

// CreatePane starts a pane.
func (c *Client) CreatePane(ctx context.Context, req PaneCreateRequest) (PaneInfo, error) {
	var out PaneCreateResponse
	err := c.Call(ctx, VerbPaneCreate, &req, &out)
	return out.Pane, err
}

// WritePane writes to a pane. Bracketed marks the data as a paste; see
// [PaneWriteRequest].
func (c *Client) WritePane(ctx context.Context, sessionID, paneID string, data []byte, bracketed bool) (int, error) {
	var out PaneWriteResponse
	err := c.Call(ctx, VerbPaneWrite, &PaneWriteRequest{
		SessionID: sessionID, PaneID: paneID, Data: data, Bracketed: bracketed,
	}, &out)
	return out.N, err
}

// SendPaneKey delivers one key press to a pane; the daemon's backend encodes it.
func (c *Client) SendPaneKey(ctx context.Context, sessionID, paneID string, k pane.KeyEvent) error {
	return c.Call(ctx, VerbPaneInput, &PaneInputRequest{SessionID: sessionID, PaneID: paneID, Key: &k}, &PaneInputResponse{})
}

// SendPaneMouse delivers one mouse event to a pane. The daemon's backend drops
// it when the program has not enabled mouse reporting.
func (c *Client) SendPaneMouse(ctx context.Context, sessionID, paneID string, m pane.MouseEvent) error {
	return c.Call(ctx, VerbPaneInput, &PaneInputRequest{SessionID: sessionID, PaneID: paneID, Mouse: &m}, &PaneInputResponse{})
}

// ResizePane resizes a pane and returns the size applied.
func (c *Client) ResizePane(ctx context.Context, sessionID, paneID string, cols, rows int) (int, int, error) {
	var out PaneResizeResponse
	err := c.Call(ctx, VerbPaneResize, &PaneResizeRequest{
		SessionID: sessionID, PaneID: paneID, Cols: cols, Rows: rows,
	}, &out)
	return out.Cols, out.Rows, err
}

// ClosePane closes one pane.
func (c *Client) ClosePane(ctx context.Context, sessionID, paneID string, force bool) error {
	var out PaneCloseResponse
	return c.Call(ctx, VerbPaneClose, &PaneCloseRequest{
		SessionID: sessionID, PaneID: paneID, Force: force,
	}, &out)
}

// Attach subscribes to a session's events.
func (c *Client) Attach(ctx context.Context, req AttachRequest) (AttachResponse, error) {
	var out AttachResponse
	return out, c.Call(ctx, VerbAttach, &req, &out)
}

// Detach unsubscribes.
func (c *Client) Detach(ctx context.Context, attachID string) error {
	var out DetachResponse
	return c.Call(ctx, VerbDetach, &DetachRequest{AttachID: attachID}, &out)
}

// FetchSnapshot returns a pane's encoded snapshot. Decode it with
// pane.DecodeSnapshot, and treat a decode error as "repaint from the PTY".
func (c *Client) FetchSnapshot(ctx context.Context, req SnapshotFetchRequest) (SnapshotFetchResponse, error) {
	var out SnapshotFetchResponse
	return out, c.Call(ctx, VerbSnapshotFetch, &req, &out)
}

// Shutdown asks the daemon to stop.
func (c *Client) Shutdown(ctx context.Context, force bool) error {
	var out ShutdownResponse
	return c.Call(ctx, VerbShutdown, &ShutdownRequest{Force: force}, &out)
}

// Upgrade asks the daemon to replace its own process image while keeping its
// panes. Unlike [Client.Shutdown] it does NOT end the agents.
//
// The returned response means accepted, not finished: the exec destroys this
// connection, so a caller confirms the outcome by reconnecting and checking
// that [HelloResponse].PID is unchanged. An unchanged pid is the proof, because
// only an in-place exec keeps one — a daemon that restarted would have a new
// one, and so would new agents.
func (c *Client) Upgrade(ctx context.Context, reason string) (DaemonUpgradeResponse, error) {
	var out DaemonUpgradeResponse
	return out, c.Call(ctx, VerbDaemonUpgrade, &DaemonUpgradeRequest{Reason: reason}, &out)
}

// StartRecording starts recording a pane to an asciicast file, in the
// daemon. A daemon without [FeatureRecord] answers [CodeUnknownVerb].
func (c *Client) StartRecording(ctx context.Context, req RecordStartRequest) (RecordingInfo, error) {
	var out RecordStartResponse
	err := c.Call(ctx, VerbRecordStart, &req, &out)
	return out.Recording, err
}

// StopRecording ends a pane's recording and returns it, closed.
func (c *Client) StopRecording(ctx context.Context, req RecordStopRequest) (RecordingInfo, error) {
	var out RecordStopResponse
	err := c.Call(ctx, VerbRecordStop, &req, &out)
	return out.Recording, err
}

// ListRecordings lists the recordings in progress.
func (c *Client) ListRecordings(ctx context.Context) (RecordListResponse, error) {
	var out RecordListResponse
	return out, c.Call(ctx, VerbRecordList, &RecordListRequest{}, &out)
}
