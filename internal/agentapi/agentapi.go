// Package agentapi is hv's programmatic face: the operations an orchestrating
// agent (or a script) needs to drive a fleet of other agents through hv without
// a terminal — list them, read one's screen, type into one, wait for one.
//
// It is the one implementation behind both `hv status|peek|send|wait` and the
// `hv mcp` server, so the two can never disagree about what an agent's state is
// or about when it is safe to type into one.
//
// # What an agent is here
//
// An agent is a daemon-owned SESSION, addressed by its id or name exactly as
// `hv attach` and `hv kill` address it. Its agent is the session's FIRST pane:
// the one the session was created with. A split added later is usually a shell
// beside the agent, and the first pane does not move when focus does, so a
// script's target never changes under it.
//
// Sessions hv does not own (a Claude Code another terminal started) are not
// agents here: there is no screen to read and no input path to type into.
// `hv -json` still lists them.
//
// # State
//
// State is read exactly as `hv -json` reads it: the pane's screen is classified
// by the tuios.dev/harness manifest that identifies the pane's command (through
// fleet.HarnessSource, the same code), and a report from Claude Code's own hook
// (`hv hooks install`), when one names the pane's process, wins. On top of the
// fleet vocabulary this package adds one hard fact, [StateExited]: the pane's
// process has ended.
//
// Reading never starts a daemon and never changes anything: [API.List],
// [API.Status], [API.Peek] and [API.Wait] only fetch session lists and
// snapshots.
package agentapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/respond"
	"github.com/Dukotah/hv/internal/worktree"
	"tuios.dev/harness"
)

// Schema is the version of every JSON document this package defines. It is
// carried as the "schema" field of each top-level object. It changes only when
// a field is removed or changes meaning; adding a field does not bump it.
const Schema = 1

// States. The first six are fleet's vocabulary unchanged; StateExited and
// StateGone are this package's additions.
const (
	StateWorking      = string(fleet.StateWorking)
	StateIdle         = string(fleet.StateIdle)
	StateNeedsInput   = string(fleet.StateNeedsInput)
	StateLimitReached = string(fleet.StateLimitReached)
	StateDone         = string(fleet.StateDone)
	StateUnknown      = string(fleet.StateUnknown)
	// StateExited: the pane's process has ended. The session still exists
	// (its last screen can still be peeked) until it is killed.
	StateExited = "exited"
	// StateGone: the session no longer exists. Only [API.Wait] reports it, for
	// an agent it was watching that was killed or closed while it watched.
	StateGone = "gone"
)

// Buckets: the Inbox's grouping as short machine tokens.
const (
	BucketWaiting  = "waiting"  // needs_input, limit_reached
	BucketFinished = "finished" // idle, done
	BucketWorking  = "working"
	BucketUnknown  = "unknown"
	BucketExited   = "exited" // exited, gone
)

// Sources: where a state reading came from.
const (
	SourceScreen = "screen" // a harness manifest rule matched the pane's screen
	SourceHook   = "hook"   // Claude Code's own hook reported it
	SourceExit   = "exit"   // the pane's process has ended
	SourceNone   = "none"   // nothing could read a state
)

// HarnessDirEnv names extra directories of harness manifests (a path list),
// loaded on top of the bundled ones. It is how a custom agent — or a test's
// fake one — gets a state.
const HarnessDirEnv = "HV_HARNESS_DIR"

// Agent is one agent's identity and state. Its JSON shape is part of the
// documented API (docs/AGENT-API.md).
type Agent struct {
	// CompletedPromptAt is internal evidence for the daemon notifier.
	CompletedPromptAt time.Time `json:"-"`

	ID      string   `json:"id"`
	Name    string   `json:"name"`
	PaneID  string   `json:"paneId"`
	PID     int      `json:"pid,omitempty"`
	CWD     string   `json:"cwd"`
	Command []string `json:"command,omitempty"`
	// Harness is the manifest id that identified the pane's command
	// ("claude-code", "codex", ...), or "" when none did.
	Harness string `json:"harness"`
	State   string `json:"state"`
	Bucket  string `json:"bucket"`
	// Why is the reading's explanation, in the source's own words. Never empty.
	Why    string `json:"why"`
	Source string `json:"source"`
	Exited bool   `json:"exited"`
	// ExitCode is set once Exited: the process's status, -1 when unknown or
	// signalled. 0 is a clean finish; see [ExitOutcome].
	ExitCode *int `json:"exitCode,omitempty"`
	// ExitReason is why the process ended when it ended badly, in the
	// platform's words ("signal: killed", "exit status 3"); absent otherwise.
	ExitReason string    `json:"exitReason,omitempty"`
	Attached   int       `json:"attached"`
	CreatedAt  time.Time `json:"createdAt,omitzero"`
	// LastChange is when the agent entered its current state, when anything
	// knows: the hook's event time when a hook decided the state, the moment
	// the process ended for an exited agent, the poll that saw the change in
	// `hv wait`. SinceSeconds is how long ago that was. Both are absent when
	// unknown — a single screen reading cannot say how long it has looked so.
	LastChange   time.Time `json:"lastChange,omitzero"`
	SinceSeconds *int64    `json:"sinceSeconds,omitempty"`
	// Worktree is the git worktree hv made for the agent (`hv new -worktree`)
	// when its directory is in one; absent otherwise.
	Worktree *worktree.Worktree `json:"worktree,omitempty"`
	// Queued is how many messages `hv send -queue` holds for this agent,
	// one being delivered included. `hv queue` lists them.
	Queued int `json:"queued,omitempty"`
}

// setSince fills LastChange and SinceSeconds from t, relative to now.
func (ag *Agent) setSince(t, now time.Time) {
	if t.IsZero() {
		ag.LastChange, ag.SinceSeconds = time.Time{}, nil
		return
	}
	if t.After(now) {
		t = now
	}
	secs := int64(now.Sub(t) / time.Second)
	ag.LastChange, ag.SinceSeconds = t.UTC(), &secs
}

// Conn is the slice of [daemon.Client] this package uses. *daemon.Client
// satisfies it.
type Conn interface {
	ListSessions(ctx context.Context) ([]daemon.SessionInfo, error)
	FetchSnapshot(ctx context.Context, req daemon.SnapshotFetchRequest) (daemon.SnapshotFetchResponse, error)
	WritePane(ctx context.Context, sessionID, paneID string, data []byte, bracketed bool) (int, error)
	SendPaneKey(ctx context.Context, sessionID, paneID string, k pane.KeyEvent) error
	CreateSession(ctx context.Context, req daemon.SessionCreateRequest) (daemon.SessionInfo, error)
	KillSession(ctx context.Context, id string, force bool) error
}

var _ Conn = (*daemon.Client)(nil)

// API is the agent API over one daemon connection.
type API struct {
	// Conn is the daemon connection. Required.
	Conn Conn
	// Registry holds the harness manifests. nil loads them on first use via
	// [LoadRegistry].
	Registry *harness.Registry
	// Hooks returns the agent-hook reports (hook.Source.Scan). nil means none,
	// which is what tests want: hook state lives in the user's cache dir.
	Hooks func(ctx context.Context) []fleet.Session
	// DefaultCommand is what [API.Start] runs when the caller names nothing.
	DefaultCommand []string
	// WorktreeDir is config.json's "worktree_dir", for [StartOptions.Worktree].
	WorktreeDir string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Queue holds messages for agents that are not at rest (`hv send
	// -queue`). nil means none: queueing is refused and Agent.Queued is 0.
	Queue *respond.Queue
}

// Errors. Every error this package returns that a caller may branch on wraps
// one of these.
var (
	// ErrNotFound: no session matches the reference.
	ErrNotFound = errors.New("no such agent")
	// ErrAmbiguous: the reference matches more than one session.
	ErrAmbiguous = errors.New("ambiguous agent reference")
	// ErrRefused: the agent is not in a state where the request is safe, and
	// nothing was written to it.
	ErrRefused = errors.New("refused")
	// ErrBadInput: the request itself is unusable (empty or unsafe text, an
	// unknown condition).
	ErrBadInput = errors.New("bad input")
	// ErrTimeout: a wait ran out of time before its condition held.
	ErrTimeout = errors.New("timed out")
	// ErrDelivery: writing to the agent failed part-way. The text MAY have
	// reached the agent; it is never retried.
	ErrDelivery = errors.New("delivery failed")
)

// LoadRegistry loads the bundled harness manifests plus any in $HV_HARNESS_DIR.
// A manifest that fails to load is reported in the error and the rest still
// load, so the registry is usable even with a non-nil error.
func LoadRegistry() (*harness.Registry, error) {
	var dirs []string
	for _, d := range filepath.SplitList(os.Getenv(HarnessDirEnv)) {
		if d = strings.TrimSpace(d); d != "" {
			dirs = append(dirs, d)
		}
	}
	reg, errs := harness.Load(dirs...)
	if len(errs) == 0 {
		return reg, nil
	}
	joined := make([]error, 0, len(errs))
	for _, e := range errs {
		joined = append(joined, e)
	}
	return reg, fmt.Errorf("harness manifests: %w", errors.Join(joined...))
}

func (a *API) registry() *harness.Registry {
	if a.Registry == nil {
		a.Registry, _ = LoadRegistry()
	}
	return a.Registry
}

func (a *API) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Resolve finds the session a user-typed reference names: exact id, then exact
// name, then a unique prefix of either. A name two sessions share, or a prefix
// that matches two, is [ErrAmbiguous] — the candidates are somebody's live
// agents, and guessing between them is never right.
func Resolve(list []daemon.SessionInfo, ref string) (daemon.SessionInfo, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return daemon.SessionInfo{}, fmt.Errorf("%w: empty reference", ErrNotFound)
	}
	for _, s := range list {
		if s.ID == ref {
			return s, nil
		}
	}
	// A process-keyed id from `hv -json` ("pid:1234", or "pid:1234@<start>")
	// names the session whose agent pane runs that process. Only a LIVE pane
	// matches: a dead pane's pid may already belong to somebody else, which is
	// the reuse the qualifier exists to rule out, and while the pane lives its
	// process holds the number so no other process can.
	if pid, _, ok := fleet.ParsePIDID(ref); ok && !namedExactly(list, ref) {
		for _, s := range list {
			if len(s.Panes) > 0 && s.Panes[0].PID == pid && !s.Panes[0].Exited {
				return s, nil
			}
		}
		return daemon.SessionInfo{}, fmt.Errorf("%w: no running agent has process %d (%q)", ErrNotFound, pid, ref)
	}
	match := func(hit func(daemon.SessionInfo) bool) []daemon.SessionInfo {
		var out []daemon.SessionInfo
		for _, s := range list {
			if hit(s) {
				out = append(out, s)
			}
		}
		return out
	}
	for _, hits := range [][]daemon.SessionInfo{
		match(func(s daemon.SessionInfo) bool { return s.Name == ref }),
		match(func(s daemon.SessionInfo) bool {
			return strings.HasPrefix(s.ID, ref) || strings.HasPrefix(s.Name, ref)
		}),
	} {
		switch len(hits) {
		case 0:
			continue
		case 1:
			return hits[0], nil
		default:
			ids := make([]string, 0, len(hits))
			for _, h := range hits {
				ids = append(ids, h.ID+" ("+h.Name+")")
			}
			return daemon.SessionInfo{}, fmt.Errorf("%w: %q matches %d sessions: %s — use an id", ErrAmbiguous, ref, len(hits), strings.Join(ids, ", "))
		}
	}
	return daemon.SessionInfo{}, fmt.Errorf("%w: no session matches %q", ErrNotFound, ref)
}

// namedExactly reports whether a session is literally named ref, which beats
// reading ref as a process id.
func namedExactly(list []daemon.SessionInfo, ref string) bool {
	for _, s := range list {
		if s.Name == ref {
			return true
		}
	}
	return false
}

// reading is one agent as observed at one moment, with the screen it was read
// from, so a caller that needs both (peek, send) reads the pane once.
type reading struct {
	agent Agent
	info  daemon.SessionInfo
	snap  *pane.Snapshot // nil when the snapshot could not be fetched
	lines []string       // visible rows, trailing blank rows trimmed
	shown []string       // lines with faint cells blank, row for row (see shownText)
}

// List returns every daemon-owned agent with its state, ordered by name then id.
func (a *API) List(ctx context.Context) ([]Agent, error) {
	agents, _, err := a.list(ctx, false)
	return agents, err
}

// ListWithSplits returns the same agents as List, plus a separate reading of
// each live split for the daemon's clocks. Only the first pane is a target
// for session-addressed commands and notifications.
func (a *API) ListWithSplits(ctx context.Context) (agents, splits []Agent, err error) {
	return a.list(ctx, true)
}

func (a *API) list(ctx context.Context, includeSplits bool) (agents, splits []Agent, err error) {
	list, err := a.Conn.ListSessions(ctx)
	if err != nil {
		return nil, nil, err
	}
	hooks := a.hooks(ctx)
	agents = make([]Agent, 0, len(list))
	for _, s := range list {
		agents = append(agents, a.read(ctx, s, hooks, 0).agent)
		if !includeSplits {
			continue
		}
		// read observes the first pane. Advance only this local copy of
		// the session so each pane gets the same screen and hook rules.
		for len(s.Panes) > 1 {
			s.Panes = s.Panes[1:]
			if !s.Panes[0].Exited {
				splits = append(splits, a.read(ctx, s, hooks, 0).agent)
			}
		}
	}
	sortAgents(agents)
	return agents, splits, nil
}

func sortAgents(out []Agent) {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
}

// Status returns one agent's state.
func (a *API) Status(ctx context.Context, ref string) (Agent, error) {
	r, err := a.readRef(ctx, ref, 0)
	return r.agent, err
}

func (a *API) readRef(ctx context.Context, ref string, scrollback int) (reading, error) {
	list, err := a.Conn.ListSessions(ctx)
	if err != nil {
		return reading{}, err
	}
	s, err := Resolve(list, ref)
	if err != nil {
		return reading{}, err
	}
	return a.read(ctx, s, a.hooks(ctx), scrollback), nil
}

func (a *API) hooks(ctx context.Context) []fleet.Session {
	if a.Hooks == nil {
		return nil
	}
	return a.Hooks(ctx)
}

// read observes one session. It never fails: a pane whose screen cannot be
// fetched is an agent whose state is unknown, and says why.
func (a *API) read(ctx context.Context, s daemon.SessionInfo, hooks []fleet.Session, scrollback int) reading {
	r := reading{info: s}
	ag := Agent{
		ID: s.ID, Name: s.Name, CWD: s.CWD, Attached: s.Attached, CreatedAt: s.CreatedAt,
		State: StateUnknown, Source: SourceNone,
	}
	if len(s.Panes) == 0 {
		ag.Why = "the session has no pane"
		ag.Bucket = bucketFor(ag.State)
		r.agent = ag
		return r
	}
	p := s.Panes[0]
	ag.PaneID, ag.PID, ag.Command = p.ID, p.PID, p.Command
	if p.CWD != "" {
		ag.CWD = p.CWD
	}
	if w, ok := worktree.Of(ag.CWD); ok {
		ag.Worktree = &w
	}

	// The screen is read even for an exited pane: the daemon keeps its final
	// frame, and the last thing an agent printed is usually why it ended.
	sb := scrollback
	if sb <= 0 {
		sb = -1
	}
	if res, err := a.Conn.FetchSnapshot(ctx, daemon.SnapshotFetchRequest{SessionID: s.ID, PaneID: p.ID, ScrollbackLines: sb}); err == nil {
		if snap, err := pane.DecodeSnapshot(res.Encoded); err == nil {
			r.snap = snap
			r.lines = trimBlankTail(ScreenText(snap))
			if shown := shownText(snap); len(shown) >= len(r.lines) {
				r.shown = shown[:len(r.lines)]
			}
		} else {
			ag.Why = "the pane's screen could not be decoded: " + err.Error()
		}
	} else {
		ag.Why = "the pane's screen could not be fetched: " + err.Error()
	}

	// Identify the harness from the pane's command, and classify the screen,
	// through fleet.HarnessSource — the code `hv -json` uses — so the two
	// report the same state for the same screen with the same words.
	var screen fleet.Session
	if reg := a.registry(); reg != nil && len(p.Command) > 0 {
		hs := &fleet.HarnessSource{
			Registry: reg,
			Procs: func(context.Context) ([]fleet.Proc, error) {
				return []fleet.Proc{{PID: p.PID, Comm: commOf(p.Command[0]), Argv: p.Command, CWD: ag.CWD}}, nil
			},
		}
		if r.snap != nil {
			lines := r.lines
			hs.Screen = func(context.Context, fleet.Session) ([]string, bool) { return lines, len(lines) > 0 }
		}
		got, _ := hs.Scan(ctx)
		if len(got) == 0 {
			// The command alone did not satisfy the manifest (amp, goose and
			// qwen want an install path or a JS runtime as well), but a
			// command whose program is in hv's agent table is that agent.
			if a, ok := agents.ForCommand(p.Command); ok && reg.Lookup(a.Harness) != nil {
				proc := fleet.Proc{PID: p.PID, Comm: commOf(p.Command[0]), Argv: p.Command, CWD: ag.CWD}
				got = []fleet.Session{hs.SessionAs(ctx, a.Harness, "hv agent table: "+a.Name, proc)}
			}
		}
		if len(got) == 1 {
			screen = got[0]
			ag.Harness = got[0].Harness
			if !p.Exited && (r.snap != nil || ag.Why == "") {
				ag.State, ag.Why = string(got[0].State), got[0].StateReason
				if got[0].State != fleet.StateUnknown {
					ag.Source = SourceScreen
				}
			}
		} else if ag.Why == "" {
			ag.Why = fmt.Sprintf("no harness manifest identifies the command %q, so its screen cannot be classified (add one with $%s)", commOf(p.Command[0]), HarnessDirEnv)
		}
	}

	// A hook report wins, exactly as it does in `hv -json`'s merge: it comes
	// from a real agent event rather than a reading of the screen.
	if !p.Exited && p.PID > 0 {
		for _, h := range hooks {
			if h.PID == p.PID && h.State != "" && h.State != fleet.StateUnknown {
				if fleet.Released(screen, h) {
					break
				}
				ag.State, ag.Source = string(h.State), SourceHook
				ag.setSince(h.LastChange, a.now())
				ag.CompletedPromptAt = h.CompletedPromptAt
				ag.Why = h.StateReason
				if ag.Why == "" {
					ag.Why = "the agent's hook reported " + string(h.State)
				}
				if ag.Harness == "" {
					ag.Harness = h.Harness
				}
				break
			}
		}
	}

	if p.Exited {
		code := p.ExitCode
		ag.Exited, ag.ExitCode, ag.ExitReason = true, &code, p.ExitErr
		ag.State, ag.Source = StateExited, SourceExit
		// The outcome word leads, so "finished" and "failed" read apart at a
		// glance in a status line and in an MCP summary alike.
		_, summary := ExitOutcome(code, p.ExitErr)
		ag.Why = summary + " (the agent's process ended)"
		ag.setSince(p.ExitedAt, a.now())
	}
	if ag.Why == "" {
		ag.Why = "no source could read this agent's state"
	}
	ag.Bucket = bucketFor(ag.State)
	ag.Queued = a.queuedCount(ag)
	r.agent = ag
	// With no styling anywhere on the screen (NO_COLOR, issue #66) the faint
	// test cannot see a placeholder, so the harness's known placeholder text
	// is blanked instead.
	if r.snap != nil && ag.Harness != "" && len(r.shown) == len(r.lines) && !styled(r.snap) {
		r.shown = respond.BlankPlaceholders(ag.Harness, r.lines)
	}
	return r
}

// styled reports whether any cell on the screen carries a colour or an
// attribute. A program that draws a single styled cell draws its faint text
// faint, so only a wholly unstyled screen needs the placeholder fallback.
func styled(s *pane.Snapshot) bool {
	for _, row := range s.Grid {
		for _, c := range rowCells(row, s.Cols) {
			if c.Style != (pane.Style{}) {
				return true
			}
		}
	}
	return false
}

// commOf is the process name a command will run under: its base name, with a
// Windows executable extension removed, which is what the kernel reports and
// what manifests' detect.comm lists.
func commOf(arg0 string) string {
	base := filepath.Base(strings.ReplaceAll(arg0, `\`, "/"))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".EXE", ".CMD", ".BAT"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

func bucketFor(state string) string {
	switch state {
	case StateExited, StateGone:
		return BucketExited
	}
	switch rank.BucketFor(fleet.State(state)) {
	case rank.BucketBlocked:
		return BucketWaiting
	case rank.BucketDone:
		return BucketFinished
	case rank.BucketWorking:
		return BucketWorking
	}
	return BucketUnknown
}

func trimBlankTail(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
