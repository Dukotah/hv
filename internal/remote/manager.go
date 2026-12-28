package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Manager is a [session.Manager] backed by a daemon connection.
//
// It is the client half of hv: every mutation is a protocol call, every pane's
// grid is a local [pane.VT] mirror fed by EventPaneOutput, and the Console
// paints it through Backend with the same code that paints an in-process pane.
var _ session.Manager = (*Manager)(nil)

// Errors a Manager reports in its own right, as opposed to passing a
// *daemon.Error through.
var (
	// ErrDisconnected means the daemon connection is gone. It is what every
	// MUTATING call returns once the socket drops — the panes are fine, this
	// process just cannot reach them, so nothing about it says "exited".
	ErrDisconnected = errors.New("remote: the daemon connection is gone")
	// ErrClosed means Close has been called.
	ErrClosed = errors.New("remote: manager closed")
)

// Defaults for [Options].
const (
	// DefaultScrollbackLines is the mirror's ring size and the window asked for
	// on every snapshot fetch. A remote client is a viewer: it wants enough
	// history to scroll back through, not the daemon's whole ring, because the
	// ring crosses the socket on every resync.
	DefaultScrollbackLines = 2000

	// DefaultSubscriberBuffer matches [session.DefaultSubscriberBuffer]: deep
	// enough that a client with a stalled frame loses nothing, shallow enough
	// that a dead one costs a bounded amount of memory.
	DefaultSubscriberBuffer = 512

	// DefaultResyncSettle is how long a pane's output must be quiet before a
	// re-fetched snapshot is trusted to end a resync. See [mirror] for why a
	// quiet window is the thing that makes "no byte applied twice, no byte
	// lost" true.
	DefaultResyncSettle = 20 * time.Millisecond

	// DefaultResyncMaxWait bounds that wait. A pane under continuous output
	// never goes quiet, and a mirror that waits for quiet before painting
	// anything would freeze exactly when there is most to see. After this long
	// the snapshot is fetched anyway and the pane STAYS in resync, so it is
	// mirrored by periodic snapshots until the flood stops.
	DefaultResyncMaxWait = 250 * time.Millisecond

	// DefaultFetchTimeout bounds one snapshot fetch.
	DefaultFetchTimeout = 10 * time.Second
)

// Options configures a [Manager]. The zero value is valid.
type Options struct {
	// Name identifies this client in logs. It is NOT the viewport key: the
	// daemon keys a client's viewport by connection (see [Manager.Resize]).
	Name string
	// ScrollbackLines sizes each mirror and bounds every snapshot fetch.
	// Defaults to [DefaultScrollbackLines].
	ScrollbackLines int
	// SubscriberBuffer, ResyncSettle, ResyncMaxWait and FetchTimeout default to
	// the Default* constants above.
	SubscriberBuffer int
	ResyncSettle     time.Duration
	ResyncMaxWait    time.Duration
	FetchTimeout     time.Duration
	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.ScrollbackLines <= 0 {
		o.ScrollbackLines = DefaultScrollbackLines
	}
	if o.SubscriberBuffer <= 0 {
		o.SubscriberBuffer = DefaultSubscriberBuffer
	}
	if o.ResyncSettle <= 0 {
		o.ResyncSettle = DefaultResyncSettle
	}
	if o.ResyncMaxWait <= 0 {
		o.ResyncMaxWait = DefaultResyncMaxWait
	}
	if o.FetchTimeout <= 0 {
		o.FetchTimeout = DefaultFetchTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// Manager implements [session.Manager] over a [daemon.Client].
//
// Concurrency: one mutex guards the Manager's own maps (last known state,
// attachments, mirrors, subscribers). It is never held across a protocol call,
// because a call takes a socket round trip and the event pump must keep
// draining the client's event channel while it is in flight.
type Manager struct {
	c   *daemon.Client
	opt Options
	log *slog.Logger

	mu      sync.Mutex
	closed  bool
	known   map[session.ID]session.Info
	order   []session.ID // List order, which the daemon's own ordering decides
	attach  map[session.ID]string
	mirrors map[paneKey]*mirror
	subs    map[session.ID]map[uint64]*sub
	nextSub uint64
	// refreshing guards one in-flight background Get per session, so a storm of
	// layout events does not become a storm of calls.
	refreshing map[session.ID]bool

	// attachMu serialises the attach round trip so two concurrent Subscribes
	// cannot register two attachments for one session. It is never held with
	// m.mu, and never across anything but the attach call.
	attachMu sync.Mutex

	stop     chan struct{}
	stopOnce sync.Once
	pumpDone chan struct{}
	// lastDropped tracks daemon.Client.Dropped: the client's own event buffer
	// overflowing is a gap nobody else reports, and a mirror that does not hear
	// about it paints a hole forever.
	lastDropped uint64
	// handled counts events the pump has finished dispatching (settleEvents).
	handled atomic.Uint64
}

type paneKey struct {
	s session.ID
	p session.PaneID
}

// New returns a Manager over an already-dialled client.
//
// It takes a connected *daemon.Client rather than dialling one itself because
// dialling is a decision about WHICH daemon (and whether to start one), and that
// belongs to cmd/hv, not here.
func New(c *daemon.Client, opt Options) *Manager {
	m := &Manager{
		c:          c,
		opt:        opt.withDefaults(),
		known:      map[session.ID]session.Info{},
		attach:     map[session.ID]string{},
		mirrors:    map[paneKey]*mirror{},
		subs:       map[session.ID]map[uint64]*sub{},
		refreshing: map[session.ID]bool{},
		stop:       make(chan struct{}),
		pumpDone:   make(chan struct{}),
	}
	m.log = m.opt.Logger.With("component", "hv/remote")
	go m.pump()
	return m
}

// ---------------------------------------------------------------------------
// Connection state
// ---------------------------------------------------------------------------

// connAlive reports whether the SOCKET is still up, which is a different
// question from whether this Manager is open: Close detaches, and it has to be
// able to do so on a live connection it is about to stop using.
func (m *Manager) connAlive() bool {
	select {
	case <-m.c.Done():
		return false
	default:
		return true
	}
}

// alive reports whether calls can still reach the daemon.
func (m *Manager) alive() bool {
	if !m.connAlive() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.closed
}

// callErr turns a failed protocol call into something a caller can switch on.
//
// The daemon has ONE not_found code and this package's callers (and
// internal/ui) switch on session's two sentinels, so the scope of the call
// decides which one it becomes: a pane-scoped verb that says not_found is about
// its pane, a session-scoped one about its session. The *daemon.Error is kept in
// the chain either way, so a caller that wants the code can still read it.
func (m *Manager) callErr(err error, id session.ID, p session.PaneID) error {
	if err == nil {
		return nil
	}
	if !m.alive() {
		// A call that failed because the socket died is not a missing session.
		// Saying "no such session" here is how a client ends up telling the user
		// their agents are gone when they are running perfectly well.
		return fmt.Errorf("%w: %w", ErrDisconnected, err)
	}
	var de *daemon.Error
	if errors.As(err, &de) && de.Code == daemon.CodeNotFound {
		if p != "" {
			return fmt.Errorf("%w: %s: %w", session.ErrNoPane, p, err)
		}
		return fmt.Errorf("%w: %s: %w", session.ErrNoSession, id, err)
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: %w", ErrDisconnected, err)
	}
	return err
}

// guard is the precondition every call shares.
func (m *Manager) guard(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if !m.alive() {
		return ErrDisconnected
	}
	return nil
}

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

// Create starts a session on the daemon.
//
// Two parts of [session.CreateSpec] do not cross the wire: Constraints and
// PaneSpec.ScrollbackLines. They are the daemon's to choose — the layout tree
// and the pane ring live there — and inventing a protocol field for a client's
// preference would let two clients disagree about one session's sizing rules.
func (m *Manager) Create(ctx context.Context, spec session.CreateSpec) (session.Info, error) {
	if err := m.guard(ctx); err != nil {
		return session.Info{}, err
	}
	req := daemon.SessionCreateRequest{
		Name:   spec.Name,
		Origin: spec.Origin,
		Cols:   spec.Cols,
		Rows:   spec.Rows,
	}
	if spec.First != nil {
		req.Command = spec.First.Command
		req.CWD = spec.First.Dir
		req.Env = spec.First.Env
	}
	si, err := m.c.CreateSession(ctx, req)
	if err != nil {
		return session.Info{}, m.callErr(err, "", "")
	}
	info := m.sessionInfo(si)
	m.remember(info)
	return info, nil
}

// List lists sessions.
//
// When the connection is gone it answers from the last known state instead of
// failing: the panes are still there, and a Console that blanks its session list
// the moment a socket drops is strictly less useful than one that shows what it
// last saw. Mutating calls are where the error surfaces.
func (m *Manager) List(ctx context.Context) ([]session.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !m.alive() {
		return m.cachedList(), nil
	}
	sis, err := m.c.ListSessions(ctx)
	if err != nil {
		if cached := m.cachedList(); len(cached) > 0 && !m.alive() {
			return cached, nil
		}
		return nil, m.callErr(err, "", "")
	}
	out := make([]session.Info, 0, len(sis))
	for _, si := range sis {
		out = append(out, m.sessionInfo(si))
	}
	m.rememberAll(out)
	return out, nil
}

// Get returns one session, from the last known state when the connection is
// gone. See [Manager.List].
func (m *Manager) Get(ctx context.Context, id session.ID) (session.Info, error) {
	if err := ctx.Err(); err != nil {
		return session.Info{}, err
	}
	if !m.alive() {
		return m.cachedGet(id)
	}
	sis, err := m.c.ListSessions(ctx)
	if err != nil {
		if !m.alive() {
			return m.cachedGet(id)
		}
		return session.Info{}, m.callErr(err, id, "")
	}
	var out []session.Info
	for _, si := range sis {
		out = append(out, m.sessionInfo(si))
	}
	m.rememberAll(out)
	for _, info := range out {
		if info.ID == id {
			m.resizeMirrors(info)
			return info, nil
		}
	}
	return session.Info{}, fmt.Errorf("%w: %s", session.ErrNoSession, id)
}

// Kill ends a session and every pane in it. It is one of the two calls in this
// package that is allowed to end a process.
func (m *Manager) Kill(ctx context.Context, id session.ID) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	if err := m.c.KillSession(ctx, string(id), false); err != nil {
		return m.callErr(err, id, "")
	}
	m.forgetSession(id)
	return nil
}

// ---------------------------------------------------------------------------
// Panes
// ---------------------------------------------------------------------------

// NewPane starts a pane, splitting spec.Target when one is named.
func (m *Manager) NewPane(ctx context.Context, id session.ID, spec session.PaneSpec) (session.PaneInfo, error) {
	if err := m.guard(ctx); err != nil {
		return session.PaneInfo{}, err
	}
	dir, err := splitDirection(spec.Split)
	if err != nil {
		return session.PaneInfo{}, err
	}
	pi, err := m.c.CreatePane(ctx, daemon.PaneCreateRequest{
		SessionID: string(id),
		Command:   spec.Command,
		CWD:       spec.Dir,
		Env:       spec.Env,
		SplitFrom: string(spec.Target),
		Direction: dir,
	})
	if err != nil {
		return session.PaneInfo{}, m.callErr(err, id, spec.Target)
	}
	// The pane's geometry comes from the session's layout, not from the create
	// response: PaneInfo on the wire carries no layout node, and guessing one
	// here would be the second source of truth the package doc forbids. A
	// refresh is cheap and the layout event is coming anyway.
	out := paneInfo(pi, layout.Info{ID: session.PaneID(pi.ID), Leaf: true})
	if info, err := m.Get(ctx, id); err == nil {
		for _, have := range info.Panes {
			if have.ID == out.ID {
				return have, nil
			}
		}
	}
	return out, nil
}

// ClosePane closes one pane. The other call allowed to end a process.
func (m *Manager) ClosePane(ctx context.Context, id session.ID, p session.PaneID) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	if err := m.c.ClosePane(ctx, string(id), string(p), false); err != nil {
		return m.callErr(err, id, p)
	}
	m.dropMirror(id, p)
	return nil
}

// Write sends raw bytes to a pane.
//
// Bracketed is deliberately false: this is the raw path, and the daemon REFUSES
// a raw write containing paste markers. Anything that means a key, a mouse
// report or a paste goes through internal/input and the pane's backend, so
// the ESC[201~ injection sanitizePaste exists to stop cannot be re-opened by
// routing a paste through the wire. See rule 4 in this package's doc comment.
func (m *Manager) Write(ctx context.Context, id session.ID, p session.PaneID, b []byte) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	n, err := m.c.WritePane(ctx, string(id), string(p), b, false)
	if err != nil {
		return m.callErr(err, id, p)
	}
	if n != len(b) {
		return fmt.Errorf("remote: short write to pane %s: %d of %d bytes", p, n, len(b))
	}
	return nil
}

// Resize registers THIS PROCESS's viewport.
//
// The client argument is ignored, and that is the correct behaviour rather than
// an omission: a Manager is one connection, the daemon keys viewports BY
// connection, and the smallest-attached-viewport rule is applied there across
// every attached client. A client that tried to compute the effective size
// locally would be second-guessing a minimum it cannot see the other half of.
//
// A non-positive size means "forget my viewport" in [session.Manager]'s
// vocabulary, which the wire has no verb for — pane.resize rejects it. This
// process releases its viewport by detaching, which [Manager.Close] does, so a
// non-positive size is accepted as a no-op rather than sent and refused.
//
// Because detaching is the ONLY way back, this attaches first. pane.resize
// registers a viewport hold on the daemon whether or not the client ever
// attached, and the daemon releases that hold on detach or on the connection
// dropping — so a Manager that resized without an attachment had nothing for
// Close to detach, and left the session clamped to its size until the whole
// process exited. A terminal that closes while another is still watching has to
// stop constraining the session; see
// TestTheSessionGrowsBackWhenTheSmallestClientCloses.
func (m *Manager) Resize(ctx context.Context, id session.ID, _ string, cols, rows int) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	if cols < 1 || rows < 1 {
		return nil
	}
	if err := m.ensureAttached(ctx, id); err != nil {
		return err
	}
	if _, _, err := m.c.ResizePane(ctx, string(id), "", cols, rows); err != nil {
		return m.callErr(err, id, "")
	}
	return nil
}

// Focus moves the session's keyboard focus.
func (m *Manager) Focus(ctx context.Context, id session.ID, p session.PaneID) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	var out daemon.PaneFocusResponse
	req := daemon.PaneFocusRequest{SessionID: string(id), PaneID: string(p)}
	if err := m.c.Call(ctx, daemon.VerbPaneFocus, &req, &out); err != nil {
		return m.callErr(err, id, p)
	}
	m.noteFocus(id, session.PaneID(out.Focused))
	return nil
}

// ErrNoSplitRatio is returned by SetRatio when the running daemon predates
// split resizing. It is not a failure to retry: the daemon has to be restarted
// on a newer hv first.
var ErrNoSplitRatio = errors.New("the running hv daemon is older than split resizing; restart it on this version to resize splits")

var _ session.RatioSetter = (*Manager)(nil)

// SetRatio implements [session.RatioSetter] over the protocol. An older daemon
// is told nothing it does not know: the feature is checked first.
func (m *Manager) SetRatio(ctx context.Context, id session.ID, split layout.ID, ratio float64) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	if !m.c.Hello().Has(daemon.FeatureSplitRatio) {
		return ErrNoSplitRatio
	}
	req := daemon.SplitRatioRequest{SessionID: string(id), SplitID: string(split), Ratio: ratio}
	var out daemon.SplitRatioResponse
	if err := m.c.Call(ctx, daemon.VerbSplitRatio, &req, &out); err != nil {
		return m.callErr(err, id, "")
	}
	return nil
}

// ErrNoWorkspaces is returned by workspace calls when the running daemon
// predates named workspaces. The client checks [daemon.FeatureWorkspaces]
// before sending the verb, so an older daemon is never asked for it.
var ErrNoWorkspaces = errors.New("the running hv background service is older than workspaces; restart it on this version to use workspaces")

var _ session.Workspacer = (*Manager)(nil)

// SupportsWorkspaces reports whether the connected daemon advertises
// [daemon.FeatureWorkspaces]. Callers like the Console check this so an older
// daemon gets an immediate explanation and never receives a verb it does not
// understand.
func (m *Manager) SupportsWorkspaces() bool {
	return m.c.Hello().Has(daemon.FeatureWorkspaces)
}

// CreateWorkspace implements [session.Workspacer].
func (m *Manager) CreateWorkspace(ctx context.Context, id session.ID, name string) (session.Info, error) {
	return m.workspaceCall(ctx, id, daemon.SessionWorkspaceRequest{
		Op:   daemon.WorkspaceCreate,
		Name: name,
	})
}

// RenameWorkspace implements [session.Workspacer].
func (m *Manager) RenameWorkspace(ctx context.Context, id session.ID, oldName, newName string) (session.Info, error) {
	return m.workspaceCall(ctx, id, daemon.SessionWorkspaceRequest{
		Op:     daemon.WorkspaceRename,
		Name:   oldName,
		Target: newName,
	})
}

// SwitchWorkspace implements [session.Workspacer].
func (m *Manager) SwitchWorkspace(ctx context.Context, id session.ID, name string) (session.Info, error) {
	return m.workspaceCall(ctx, id, daemon.SessionWorkspaceRequest{
		Op:   daemon.WorkspaceSwitch,
		Name: name,
	})
}

// CloseWorkspace implements [session.Workspacer].
func (m *Manager) CloseWorkspace(ctx context.Context, id session.ID, name string) (session.Info, error) {
	return m.workspaceCall(ctx, id, daemon.SessionWorkspaceRequest{
		Op:   daemon.WorkspaceClose,
		Name: name,
	})
}

// MovePaneToWorkspace implements [session.Workspacer].
func (m *Manager) MovePaneToWorkspace(ctx context.Context, id session.ID, pane session.PaneID, workspace string) (session.Info, error) {
	return m.workspaceCall(ctx, id, daemon.SessionWorkspaceRequest{
		Op:     daemon.WorkspaceMove,
		PaneID: string(pane),
		Target: workspace,
	})
}

func (m *Manager) workspaceCall(ctx context.Context, id session.ID, req daemon.SessionWorkspaceRequest) (session.Info, error) {
	if err := m.guard(ctx); err != nil {
		return session.Info{}, err
	}
	if !m.c.Hello().Has(daemon.FeatureWorkspaces) {
		return session.Info{}, ErrNoWorkspaces
	}
	req.SessionID = string(id)
	si, err := m.c.Workspace(ctx, req)
	if err != nil {
		return session.Info{}, m.workspaceErr(err, id, session.PaneID(req.PaneID))
	}
	info := m.sessionInfo(si)
	m.remember(info)
	m.resizeMirrors(info)
	// When this client is NOT attached to the session's event stream, existing
	// mirrors for panes in the newly active workspace did not receive live
	// EventPaneOutput while the workspace was hidden. Refresh them synchronously
	// so callers always see the current screen.
	if req.Op == daemon.WorkspaceSwitch {
		m.mu.Lock()
		_, attached := m.attach[id]
		var unattached []*mirror
		if !attached {
			for _, p := range info.ActivePanes() {
				if mi, ok := m.mirrors[paneKey{id, p.ID}]; ok {
					unattached = append(unattached, mi)
				}
			}
		}
		m.mu.Unlock()
		for _, mi := range unattached {
			_ = mi.seed(ctx)
		}
	}
	return info, nil
}

type remoteWorkspaceErr struct {
	sentinel error
	msg      string
	cause    error
}

func (e *remoteWorkspaceErr) Error() string { return e.msg }
func (e *remoteWorkspaceErr) Unwrap() []error {
	if e.sentinel == nil {
		return []error{e.cause}
	}
	return []error{e.sentinel, e.cause}
}

func (m *Manager) workspaceErr(err error, id session.ID, p session.PaneID) error {
	if err == nil {
		return nil
	}
	if !m.alive() {
		return fmt.Errorf("%w: %w", ErrDisconnected, err)
	}
	var de *daemon.Error
	if errors.As(err, &de) {
		var sentinel error
		switch de.Code {
		case daemon.CodeUnimplemented, daemon.CodeUnknownVerb:
			return ErrNoWorkspaces
		case daemon.CodeNoWorkspace:
			sentinel = session.ErrNoWorkspace
		case daemon.CodeWorkspaceNotEmpty:
			sentinel = session.ErrWorkspaceNotEmpty
		case daemon.CodeLastWorkspace:
			sentinel = session.ErrLastWorkspace
		case daemon.CodeWorkspaceExists:
			sentinel = session.ErrWorkspaceExists
		case daemon.CodeWorkspaceName:
			sentinel = session.ErrWorkspaceName
		case daemon.CodeBadRequest:
			// Keep malformed request messages readable.
		default:
			return m.callErr(err, id, p)
		}
		return &remoteWorkspaceErr{sentinel: sentinel, msg: de.Message, cause: err}
	}
	return m.callErr(err, id, p)
}

// Zoom zooms a pane to fill its workspace, or unzooms.
func (m *Manager) Zoom(ctx context.Context, id session.ID, p session.PaneID, zoom bool) error {
	if err := m.guard(ctx); err != nil {
		return err
	}
	req := daemon.PaneZoomRequest{SessionID: string(id), PaneID: string(p), Zoom: zoom}
	var out daemon.PaneZoomResponse
	if err := m.c.Call(ctx, daemon.VerbPaneZoom, &req, &out); err != nil {
		return m.callErr(err, id, p)
	}
	// Older daemons only report zoom in the acknowledgement.
	m.mu.Lock()
	if info, ok := m.known[id]; ok {
		info.Zoomed = ""
		if out.Zoomed {
			info.Zoomed = p
		}
		m.known[id] = info
	}
	m.mu.Unlock()
	return nil
}

// Snapshot returns the DAEMON's encoded snapshot of a pane, not the mirror's.
// The daemon's grid is the authoritative one; answering from the mirror would
// hand a caller this client's possibly-stale copy of a copy.
func (m *Manager) Snapshot(ctx context.Context, id session.ID, p session.PaneID, scrollbackLines int) ([]byte, error) {
	if err := m.guard(ctx); err != nil {
		return nil, err
	}
	res, err := m.c.FetchSnapshot(ctx, daemon.SnapshotFetchRequest{
		SessionID:       string(id),
		PaneID:          string(p),
		ScrollbackLines: scrollbackLines,
	})
	if err != nil {
		return nil, m.callErr(err, id, p)
	}
	return res.Encoded, nil
}

// Backend returns this client's local mirror of a pane: a real [pane.VT], fed
// the pane's output bytes, so internal/ui paints a remote pane with exactly
// the code that paints a local one.
//
// It returns (nil, false) for a pane this client has never heard of. A pane it
// HAS heard of always answers, even when the connection has since dropped: the
// last grid the user saw is far more useful than a blank one, and per rule 2 a
// dead daemon is not a dead pane.
func (m *Manager) Backend(id session.ID, p session.PaneID) (pane.PaneBackend, bool) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false
	}
	if mi, ok := m.mirrors[paneKey{id, p}]; ok {
		m.mu.Unlock()
		return mi.be, true
	}
	cols, rows, known := m.paneSizeLocked(id, p)
	if !known {
		m.mu.Unlock()
		return nil, false
	}
	mi := m.newMirrorLocked(id, p, cols, rows)
	m.mu.Unlock()

	// Seed synchronously. A renderer calls Backend because it is about to paint,
	// and on a quiet session nothing would arrive to trigger a repaint of an
	// asynchronously-filled grid: the user would stare at an empty pane until
	// the agent next said something.
	ctx, cancel := context.WithTimeout(context.Background(), m.opt.FetchTimeout)
	defer cancel()
	if err := mi.seed(ctx); err != nil {
		// A mirror that could not be seeded is still the right thing to return:
		// it is blank rather than wrong, and it stays in resync, so the first
		// successful fetch fills it.
		m.log.Debug("could not seed a pane mirror", "session", id, "pane", p, "err", err)
	}
	return mi.be, true
}

// ---------------------------------------------------------------------------
// Close
// ---------------------------------------------------------------------------

// Close detaches, stops the event pump and drops every mirror.
//
// It kills NOTHING. Per rule 3 of this package's doc comment, and exactly as
// [session.Mux.Close] behaves, a client going away must not touch a pane: that
// is the entire reason the daemon exists. It does not close the *daemon.Client
// either, because the Manager did not dial it.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	attachments := m.attach
	m.attach = map[session.ID]string{}
	mirrors := m.mirrors
	m.mirrors = map[paneKey]*mirror{}
	// Subscriber channels are closed HERE, under the lock, because every send
	// also happens under it: closing from outside it races a fan-out.
	for _, set := range m.subs {
		for _, s := range set {
			s.closeStream()
		}
	}
	m.subs = map[session.ID]map[uint64]*sub{}
	m.mu.Unlock()

	m.stopOnce.Do(func() { close(m.stop) })

	// Detach politely while the socket is still up, so the daemon gives this
	// client's viewport back and the session grows to the next smallest client
	// instead of staying clamped to a terminal that has gone.
	if m.connAlive() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		for _, aid := range attachments {
			if err := m.c.Detach(ctx, aid); err != nil {
				m.log.Debug("detach on close failed", "attach", aid, "err", err)
			}
		}
		cancel()
	}
	for _, mi := range mirrors {
		mi.close()
	}
	<-m.pumpDone
	return nil
}

// ---------------------------------------------------------------------------
// Last known state
// ---------------------------------------------------------------------------

func (m *Manager) remember(info session.Info) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rememberLocked(info)
}

func (m *Manager) rememberLocked(info session.Info) {
	if _, seen := m.known[info.ID]; !seen {
		m.order = append(m.order, info.ID)
	}
	m.known[info.ID] = info
}

func (m *Manager) rememberAll(infos []session.Info) {
	m.mu.Lock()
	defer m.mu.Unlock()
	live := make(map[session.ID]bool, len(infos))
	m.order = m.order[:0]
	for _, info := range infos {
		live[info.ID] = true
		m.known[info.ID] = info
		m.order = append(m.order, info.ID)
	}
	for id := range m.known {
		if !live[id] {
			delete(m.known, id)
		}
	}
}

func (m *Manager) cachedList() []session.Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]session.Info, 0, len(m.known))
	for _, id := range m.order {
		if info, ok := m.known[id]; ok {
			out = append(out, info)
		}
	}
	return out
}

func (m *Manager) cachedGet(id session.ID) (session.Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if info, ok := m.known[id]; ok {
		return info, nil
	}
	return session.Info{}, fmt.Errorf("%w: %s", session.ErrNoSession, id)
}

func (m *Manager) forgetSession(id session.ID) {
	m.mu.Lock()
	delete(m.known, id)
	for i, have := range m.order {
		if have == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	var gone []*mirror
	for k, mi := range m.mirrors {
		if k.s == id {
			gone = append(gone, mi)
			delete(m.mirrors, k)
		}
	}
	delete(m.attach, id)
	m.mu.Unlock()
	for _, mi := range gone {
		mi.close()
	}
}

// noteFocus keeps the cached Info's focus current between refreshes, so a UI
// that reads Get right after Focus does not see the old pane highlighted.
func (m *Manager) noteFocus(id session.ID, p session.PaneID) {
	if p == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if info, ok := m.known[id]; ok {
		info.Focused = p
		m.known[id] = info
	}
}

func (m *Manager) paneSizeLocked(id session.ID, p session.PaneID) (cols, rows int, ok bool) {
	info, found := m.known[id]
	if !found {
		return 0, 0, false
	}
	for _, have := range info.Panes {
		if have.ID == p {
			return have.Cols, have.Rows, true
		}
	}
	return 0, 0, false
}

// ---------------------------------------------------------------------------
// Mapping
// ---------------------------------------------------------------------------

// sessionInfo maps a wire SessionInfo back into a session.Info WITH geometry.
//
// The geometry is matched by pane ID against SessionLayout.Nodes rather than by
// position, because the two slices are built by different loops in the daemon
// and a client that assumed they line up would tile a remote session subtly
// wrong the first time a pane was closed. A pane with no node keeps a zero
// layout.Info: an absent node is not a reason to invent one.
func (m *Manager) sessionInfo(in daemon.SessionInfo) session.Info {
	out := session.Info{
		ID:        session.ID(in.ID),
		Name:      in.Name,
		Workspace: in.Workspace,
		Focused:   session.PaneID(in.Focused),
		Attached:  in.Attached,
		Created:   in.CreatedAt,
		Origin:    in.Origin,
	}
	if len(in.Workspaces) > 0 {
		out.Workspaces = make([]session.WorkspaceInfo, len(in.Workspaces))
		for i, w := range in.Workspaces {
			out.Workspaces[i] = session.WorkspaceInfo{Name: w.Name, Panes: w.Panes}
		}
	}
	if in.Zoomed != nil {
		out.Zoomed = session.PaneID(*in.Zoomed)
	} else if last, err := m.cachedGet(out.ID); err == nil && last.Workspace == out.Workspace && last.Zoomed != "" {
		// A legacy list cannot tell us about another client. Preserve an
		// acknowledged zoom only while the same pane still exists.
		for _, p := range in.Panes {
			if session.PaneID(p.ID) == last.Zoomed {
				out.Zoomed = last.Zoomed
				break
			}
		}
	}
	nodes := map[layout.ID]layout.Info{}
	if len(in.Layout) > 0 {
		var sl daemon.SessionLayout
		if err := daemon.UnmarshalPayload(in.Layout, &sl); err == nil {
			for _, n := range sl.Nodes {
				nodes[n.ID] = n
			}
			if len(sl.Tree) > 0 {
				out.Layout = append([]byte(nil), sl.Tree...)
			}
		}
	}
	for _, p := range in.Panes {
		out.Panes = append(out.Panes, paneInfo(p, nodes[layout.ID(p.ID)]))
	}
	return out
}

func paneInfo(in daemon.PaneInfo, geom layout.Info) session.PaneInfo {
	return session.PaneInfo{
		ID:        session.PaneID(in.ID),
		Workspace: in.Workspace,
		Geometry:  geom,
		Cols:      in.Cols,
		Rows:      in.Rows,
		Title:     in.Title,
		Pid:       in.PID,
		Exited:    in.Exited,
		ExitErr:   in.ExitErr,
		ExitCode:  in.ExitCode,
		ExitedAt:  in.ExitedAt,
		Command:   in.Command,
		Dir:       in.CWD,
		// Absent from an older daemon, which leaves them zero: not known.
		HeldState: in.HeldState,
		HeldSince: in.HeldSince,
	}
}

func splitDirection(o layout.Orient) (daemon.SplitDirection, error) {
	switch o {
	case 0:
		return daemon.SplitNone, nil
	case layout.Columns:
		return daemon.SplitHorizontal, nil
	case layout.Rows:
		return daemon.SplitVertical, nil
	default:
		return daemon.SplitNone, fmt.Errorf("remote: unknown split orientation %v", o)
	}
}
