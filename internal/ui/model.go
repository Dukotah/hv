package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"tuios.dev/harness"

	"github.com/Dukotah/hv/internal/actions"
	"github.com/Dukotah/hv/internal/aside"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/projects"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/usage"
	"github.com/Dukotah/hv/internal/worktree"
)

// logLines is how much of a background session's tail the preview pane asks for.
// Generous, because the pane crops to its own height; cheap, because Logs is a
// single read on the daemon's log file.
const logLines = 200

// paneFPS is the pane view's floor: how often it repaints and counts towards a
// sync when nothing wakes it sooner.
//
// Output does wake it sooner. wake.go subscribes to each visible session and
// marks the panes that printed, so a frame follows output at once and an idle
// pane costs no Damage call at all. The tick is still needed for what events do
// not carry (the periodic re-read of the session's shape) and for a Manager
// whose events cannot be had, which is polled exactly as before.
const paneFPS = 33 * time.Millisecond

// paneSyncEvery is how many ticks pass between asking the Manager for the
// session's shape. Output is read every tick; the pane LIST changes rarely.
const paneSyncEvery = 15

type tickMsg time.Time

// paneTickMsg drives the pane view's repaint. It is only rescheduled while the
// Console is in modePanes, so the Inbox costs exactly what it did in Phase 1.
type paneTickMsg time.Time

// ownersMsg carries the sessions hv itself owns, so the Inbox can tell an
// attach-by-handoff from an attach-into-a-pane.
type ownersMsg struct {
	Sessions []session.Info
	Err      error
}

type scanMsg scanResult

type logsMsg struct {
	ID   string
	Text string
	Err  error
}

// actionMsg reports a completed Runner call. Verb is for the status bar ("stop",
// "respawn", "attach"); NewID is set by actNew.
type actionMsg struct {
	Verb  string
	ID    string
	NewID string
	Err   error
}

type model struct {
	sources []fleet.Source
	runner  actions.Runner
	poll    time.Duration

	// Last good fleet. Never cleared on error — the whole point of the degrade
	// rule is that a failed poll costs freshness, not the screen.
	items  []rank.Item
	counts map[rank.Bucket]int
	// lost is the last run's agents, offered back until restored or dismissed.
	lost      []roster.Entry
	restoring bool
	lastOK    time.Time

	// focusID is the pin. Not an index. Ever.
	focusID string

	// worktrees caches worktree.Of per cwd for the rows on screen; cleared on
	// every scan (worktreeOf).
	worktrees map[string]*worktree.Worktree

	mode    mode
	filter  string
	prompt  string
	grouped bool

	// annotator supplies tmux targets. A field, not a call to defaultAnnotator()
	// inside the cmd, so a test can nil it out and never shell out to tmux.
	annotator annotator
	// tracker remembers each session's state between polls, to stamp when it
	// changed (scan.go).
	tracker   *rank.Tracker
	readUsage func(fleet.Session, time.Time) *usage.Report
	usage     map[string]usage.Report // by session id, from the last scan
	// notifier decides and sends "an agent is waiting" notifications
	// (notify.go).
	notifier consoleNotifier
	// asides is the agents set aside with m, z or Z (aside.go), by session
	// ID; asidePath the cache file they are shared through, "" in a test.
	asides    aside.Marks
	asidePath string
	// asideNote is the status line m, z or Z last wrote, about which agent,
	// and whether it said the agent was set aside. A mark changed elsewhere
	// (`hv ack` in another terminal) makes it false, and applyAsides clears it.
	asideNote asideNote

	logID   string
	logText string
	logErr  error

	// Answering from the Inbox (answer.go). peek is the focused waiting
	// agent's prompt as last read; answer is the reading `p` was pressed on,
	// which the option number is checked against. registry nil means the
	// bundled manifests.
	peek     *answerPeek
	answer   *answerPeek
	registry *harness.Registry

	status string // transient message (last action result)
	// statusShort is a shorter wording of status, shown when status does not
	// fit the footer. It counts only while status is still statusShort.long.
	statusShort statusFit
	scanErr     error // sticky until a clean poll
	width       int
	height      int
	attaching   bool

	// panes is the Phase 2e pane view. Nil when this process has no session
	// Manager, in which case the Console is the Phase 1 Inbox exactly.
	panes *paneView
	// owned is the hv-owned sessions, keyed by every identity a fleet row might
	// carry for them. Refreshed on the same poll as the fleet.
	owned    map[string]session.ID
	ownedErr error
	// synth is the ids of the rows mergeOwned added for agents the fleet scan
	// did not report, so the next merge can tell them from scanned rows.
	synth     map[string]bool
	paneTicks int
	// want is the session to open the pane view on at startup, from
	// Options.Session.
	want session.ID

	// Settings (settings.go). cfg is the config FILE's contents; baseCommand is
	// the agent command before the skip-permissions switch is applied.
	cfg         config.Config
	baseCommand []string
	setIdx      int
	// pick is the new-agent box's choice of agent (agentpick.go).
	pick agentPick
	// path is the agents the empty list found on PATH, as of pathAt
	// (firstrun.go).
	path   onPath
	pathAt time.Time

	// sessions is the daemon's session list in tab order (tabs.go).
	sessions []session.Info
	// Where the list was last drawn, for the mouse.
	listTop, listW    int
	listHit           []int
	projRowY, projTop int

	// The project picker (projectpick.go).
	projectRoots []string
	projList     []projects.Project
	projQuery    string
	projIdx      int
	projLoading  bool

	// The overseer panel (overseer.go), and how to start an overseer for it.
	ov            overseerPanel
	startOverseer func(ctx context.Context, cols, rows int) (session.ID, error)
}

func newModel(opts Options) *model {
	poll := time.Duration(opts.PollSeconds) * time.Second
	if opts.PollSeconds <= 0 {
		poll = 2 * time.Second
	}
	m := &model{
		sources: opts.Sources,
		runner:  opts.Runner,
		poll:    poll,
		counts:  map[rank.Bucket]int{},
		grouped: true,
		width:   80,
		height:  24,
		// Phase 1 has exactly one annotator and no reason to make it an Option:
		// cmd/hv would only ever pass this. A test nils the field.
		annotator: defaultAnnotator(),
		tracker:   rank.NewTracker(),
		owned:     map[string]session.ID{},

		readUsage:    opts.Usage,
		projectRoots: opts.ProjectRoots,
		status:       opts.Notice,
		lost:         opts.Lost,

		startOverseer: opts.StartOverseer,
	}
	m.cfg, _ = config.LoadFile()
	m.baseCommand = opts.PaneCommand
	if len(opts.PaneCommand) > 0 {
		m.applyConfig()
	}
	if opts.Manager != nil {
		m.panes = newPaneView(opts.Manager, opts.Client)
		m.panes.harnessForPID = func(pid int) string {
			for _, item := range m.items {
				if item.Session.PID == pid && item.Session.Harness != "" {
					return item.Session.Harness
				}
			}
			return ""
		}
		m.want = opts.Session
	}
	return m
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.scanCmd(), m.tickCmd()}
	if m.panes != nil {
		cmds = append(cmds, m.ownersCmd())
		if m.want != "" {
			m.enterPanes(m.want)
			cmds = append(cmds, m.paneTickCmd())
		}
	}
	return tea.Batch(cmds...)
}

// paneTickCmd starts the pane view's two clocks: the tick, which is the floor
// and drives the periodic sync, and the output wakeup (wake.go), which draws a
// frame as soon as an agent prints.
func (m *model) paneTickCmd() tea.Cmd {
	tick := tea.Tick(paneFPS, func(t time.Time) tea.Msg { return paneTickMsg(t) })
	if m.panes == nil {
		return tick
	}
	return tea.Batch(tick, m.panes.watch.waitCmd())
}

// ownersCmd asks the Manager which sessions hv owns. Panic-proof and
// context-bounded like every other tea.Cmd here: a Manager that panics must
// cost a poll, not the user's shell.
func (m *model) ownersCmd() tea.Cmd {
	if m.panes == nil || m.panes.mgr == nil {
		return nil
	}
	mgr := m.panes.mgr
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = ownersMsg{Err: fmt.Errorf("session list unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		list, err := mgr.List(ctx)
		return ownersMsg{Sessions: list, Err: err}
	}
}

// enterPanes switches the Console into the pane view. It never kills, attaches
// or otherwise disturbs the session: the pane view is a reader of the Manager
// plus a keyboard, and the panes were already running before it opened.
func (m *model) enterPanes(id session.ID) {
	if m.panes == nil {
		return
	}
	m.panes.open(id)
	m.panes.setSize(m.width, m.height)
	// Sync before the first frame rather than waiting out paneSyncEvery:
	// otherwise attaching shows "no panes" for half a second and then the real
	// session, which reads as a bug every time.
	m.panes.sync(context.Background())
	m.paneTicks = 0
	m.mode = modePanes
}

// paneOutcome does what the pane view asked for and could not do itself.
func (m *model) paneOutcome(act paneAction, cmd tea.Cmd) tea.Cmd {
	switch act {
	case paneConsole:
		m.leavePanes()
	case paneProjects:
		m.leavePanes()
		return tea.Batch(cmd, m.openProjects())
	case paneGrid:
		return tea.Batch(cmd, m.toggleGrid())
	}
	return cmd
}

// enterGrid shows every agent on one screen, with the keyboard on id.
func (m *model) enterGrid(id session.ID) {
	if m.panes == nil {
		return
	}
	if id == "" && len(m.sessions) > 0 {
		id = m.sessions[0].ID
	}
	m.panes.openGrid(id)
	m.panes.setSize(m.width, m.height)
	m.panes.sync(context.Background())
	m.paneTicks = 0
	m.mode = modePanes
}

// toggleGrid flips between the grid and the focused agent on its own. It is
// only called from the pane view, which is already ticking.
func (m *model) toggleGrid() tea.Cmd {
	if m.panes == nil {
		return nil
	}
	if m.panes.grid {
		m.enterPanes(m.panes.sid)
	} else {
		m.enterGrid(m.panes.sid)
	}
	return m.resizeCmd(m.width, m.height)
}

// leavePanes goes back to the Inbox. Per session's package doc this is a
// DETACH: nothing is killed, and the panes keep running for the next attach.
func (m *model) leavePanes() {
	if m.mode == modePanes {
		m.mode = modeList
		if m.panes != nil {
			m.panes.ws = nil
		}
	}
}

// label is what the Console calls a row: for an agent hv runs, the session's
// own name — the one its tab, `hv ls`, `hv attach` and `hv status` use —
// rather than the title Claude Code gives its conversation ("pt-alpha-c2",
// "rename-greet-user-to-greet"), which changed under the user mid-session and
// matched nothing else on the screen. Anything else keeps rowLabel.
func (m *model) label(s fleet.Session) string {
	if sid, ok := m.ownedSession(s); ok {
		for _, in := range m.sessions {
			if in.ID == sid && in.Name != "" {
				return in.Name
			}
		}
	}
	return rowLabel(s)
}

// ownedSession maps a fleet row onto an hv-owned session, if it is one.
//
// A fleet row and a Manager session are discovered by different means and need
// not share an id, so every identity either side offers is indexed: the
// Manager's own ID and Name on one side, the row's ID, SessionID and Name on
// the other. First match wins, and a row that matches nothing is a session hv
// does not own — which still gets the Phase 1 handoff.
func (m *model) ownedSession(s fleet.Session) (session.ID, bool) {
	if m.panes == nil || len(m.owned) == 0 {
		return "", false
	}
	// The pid first: it is the one identity both sides observe independently
	// and cannot disagree about. A pane's child IS the agent process the fleet
	// scan found, whereas the names differ by construction (hv names a session
	// after its directory, Claude Code names it "<dir>-<suffix>"), which is why
	// an hv-owned agent used to show up as "owned by another terminal" with a
	// dead enter key.
	if s.PID > 0 {
		if id, ok := m.owned[pidKey(s.PID)]; ok {
			return id, true
		}
	}
	for _, k := range []string{s.ID, s.SessionID, s.Name} {
		if k == "" {
			continue
		}
		if id, ok := m.owned[k]; ok {
			return id, true
		}
	}
	return "", false
}

// mergeOwned makes sure every agent hv runs is a row in the list.
//
// The list is built from the fleet scan, which finds agents by reading the
// process table for programs it recognises. An hv session the scan does not
// report was simply missing: one whose agent exited (crashed, or was quit), one
// running a command the scan does not know, and every new one for the couple of
// seconds until the next poll. Those are exactly the agents the user started
// here, they were in the tab strip, and alt+0 showed a list without them.
//
// So each such session gets a row of its own, ranked like any other. A session
// the scan DOES report keeps the scan's row, which carries the real state.
func (m *model) mergeOwned() {
	base := make([]rank.Item, 0, len(m.items))
	for _, it := range m.items {
		if !m.synth[it.Session.ID] {
			base = append(base, it)
		}
	}
	covered := make(map[session.ID]bool, len(m.sessions))
	for _, it := range base {
		if sid, ok := m.ownedSession(it.Session); ok {
			covered[sid] = true
		}
	}
	var extra []fleet.Session
	synth := map[string]bool{}
	for _, in := range m.sessions {
		if covered[in.ID] {
			continue
		}
		s := ownedRow(in)
		extra = append(extra, s)
		synth[s.ID] = true
	}
	changed := len(base) != len(m.items) || len(extra) > 0
	m.synth = synth
	if !changed {
		return
	}
	// Merged bucket by bucket rather than re-ranked, so the scanned rows keep
	// exactly the order and wording the scan gave them.
	added := rank.Inbox(extra, time.Now())
	// These rows all say the same thing (state not read), so rank orders them
	// by id, which put proj10 between proj01 and proj02. Tab order instead: the
	// list then reads in the same order as the tab strip and alt+number.
	tab := make(map[string]int, len(m.sessions))
	for i, in := range m.sessions {
		tab[string(in.ID)] = i
	}
	sort.SliceStable(added, func(i, j int) bool {
		return tab[added[i].Session.ID] < tab[added[j].Session.ID]
	})
	out := make([]rank.Item, 0, len(base)+len(added))
	placed := map[rank.Bucket]bool{}
	for _, b := range bucketOrder {
		placed[b] = true
		for _, it := range base {
			if it.Bucket == b {
				out = append(out, it)
			}
		}
		for _, it := range added {
			if it.Bucket == b {
				out = append(out, it)
			}
		}
	}
	for _, it := range append(base, added...) {
		if !placed[it.Bucket] {
			out = append(out, it)
		}
	}
	m.items = out
	m.counts = rank.Counts(out)
}

// ownedRow is the list row for an hv session the fleet scan did not report.
// Its id is the session's own, which is what ownedSession keys on, so enter
// opens it like any other hv row.
func ownedRow(in session.Info) fleet.Session {
	s := fleet.Session{
		ID: string(in.ID), Name: in.Name, Kind: fleet.KindInteractive,
		StartedAt: in.Created, State: fleet.StateUnknown,
		StateReason: "no agent running in it",
	}
	if p, ok := gridPane(in); ok {
		s.CWD, s.PID = p.Dir, p.Pid
		switch {
		case p.Exited:
			// Its process ended, which is a fact rather than an unread state:
			// it is in "finished" (ready for you), and exitReason's words say
			// whether it finished cleanly or failed. The key comes first: a
			// narrow row cuts the end, and the key is what to do.
			s.State, s.LastChange = fleet.StateDone, p.ExitedAt
			s.StateReason = "r restarts · exited: " + exitReason(p)
		case len(p.Command) > 0:
			// Both separators: a Windows path read by a Linux build is still a path.
			cmd := p.Command[0]
			if i := strings.LastIndexAny(cmd, `/\`); i >= 0 && i+1 < len(cmd) {
				cmd = cmd[i+1:]
			}
			s.StateReason = cmd + " running · state not read"
		default:
			s.StateReason = "running · state not read"
		}
	}
	return s
}

// pidKey is the owned-index key for a pane's child process. The prefix keeps it
// from ever colliding with a session id or a name.
func pidKey(pid int) string { return fmt.Sprintf("\x00pid:%d", pid) }

// indexOwned records every identity a fleet row might carry for one hv-owned
// session.
func indexOwned(owned map[string]session.ID, in session.Info) {
	owned[string(in.ID)] = in.ID
	if in.Name != "" {
		owned[in.Name] = in.ID
	}
	for _, p := range in.Panes {
		if p.Pid > 0 && !p.Exited {
			owned[pidKey(p.Pid)] = in.ID
		}
	}
}

func (m *model) tickCmd() tea.Cmd {
	return tea.Tick(m.poll, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *model) scanCmd() tea.Cmd {
	sources := m.sources
	ann := m.annotator
	tr := m.tracker
	var mgr session.Manager
	if m.panes != nil {
		mgr = m.panes.mgr
	}
	read := m.readUsage
	return func() tea.Msg {
		res := scanWith(context.Background(), sources, time.Now(), ann, tr, mgr)
		if read != nil {
			res.Usage = make(map[string]usage.Report, len(res.Items))
			for _, it := range res.Items {
				if u := read(it.Session, res.At); u != nil {
					res.Usage[it.Session.ID] = *u
				}
			}
		}
		return scanMsg(res)
	}
}

// logsCmd fetches the preview for a background session. Interactive sessions are
// not asked: `claude logs` rejects them, and the pane says so instead.
func (m *model) logsCmd(s fleet.Session) tea.Cmd {
	runner := m.runner
	if runner == nil || s.Kind != fleet.KindBackground {
		return nil
	}
	id := s.ID
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = logsMsg{ID: id, Err: fmt.Errorf("logs unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		text, err := runner.Logs(ctx, s, logLines)
		return logsMsg{ID: id, Text: text, Err: err}
	}
}

// runnerCmd wraps a one-shot Runner call: context-bounded, panic-proof, and it
// always reports back so the status bar can say what happened.
func (m *model) runnerCmd(verb, id string, fn func(context.Context) (string, error)) tea.Cmd {
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = actionMsg{Verb: verb, ID: id, Err: fmt.Errorf("%s unavailable: %v", verb, r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		newID, err := fn(ctx)
		return actionMsg{Verb: verb, ID: id, NewID: newID, Err: err}
	}
}

// attachCmd hands the terminal over. Attach is a HANDOFF: tea.Exec releases the
// terminal (restoring cooked mode and leaving the alt screen) before Run is
// called, and restores and redraws it after Run returns. Nothing is emulated.
//
// Runner.Attach is a Go call rather than an *exec.Cmd, so it rides in on the
// ExecCommand interface instead of tea.ExecProcess. The Set* methods are no-ops
// because Attach inherits this process's real stdio, which is exactly what the
// released terminal is.
func (m *model) attachCmd(s fleet.Session) tea.Cmd {
	runner := m.runner
	if runner == nil {
		return nil
	}
	cmd := &handoff{run: func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("attach unavailable: %v", r)
			}
		}()
		return runner.Attach(context.Background(), s)
	}}
	return tea.Exec(cmd, func(err error) tea.Msg {
		return actionMsg{Verb: "attach", ID: s.ID, Err: err}
	})
}

// handoff adapts a plain func to bubbletea's ExecCommand.
type handoff struct{ run func() error }

func (h *handoff) Run() error          { return h.run() }
func (h *handoff) SetStdin(io.Reader)  {}
func (h *handoff) SetStdout(io.Writer) {}
func (h *handoff) SetStderr(io.Writer) {}

// visible is the list as drawn: ranked, then filtered. Focus, marks and actions
// all read from this, so what 1-9 binds to is always what is on screen.
func (m *model) visible() []rank.Item {
	return filterItems(m.items, m.filter)
}

// Update is the Console's one entry point. The overseer panel (overseer.go)
// sees each message first, because while it has the keys a key press is the
// overseer's and the Inbox must not act on it, and it is kept in step after
// every message, because almost anything (a resize, a new session list, a
// mode change) can move or reshape it.
func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd, done := m.overseerUpdate(msg)
	if !done {
		_, cmd = m.update(msg)
	}
	return m, tea.Batch(cmd, m.overseerKeep())
}

func (m *model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		if m.panes != nil {
			// Report the new viewport and repaint from the geometry the Manager
			// then produces. The Manager applies the smallest-attached-viewport
			// rule, so this client must not assume its own size won.
			m.panes.setSize(msg.Width, msg.Height)
			if m.mode == modePanes {
				return m, m.resizeCmd(msg.Width, msg.Height)
			}
		}
		return m, nil

	case paneWakeMsg:
		if m.mode != modePanes || m.panes == nil {
			return m, nil // the next paneTickCmd starts a new wait
		}
		// Another client can switch workspaces between ticks. Refresh the
		// input target on a layout wake, without polling Info for output.
		if m.panes.watch.takeLayout() {
			// A client can switch away and back before this wake. The shape
			// is unchanged, but another viewer may have consumed the damage.
			m.panes.full = true
			m.panes.sync(context.Background())
			return m, tea.Batch(m.resizeIfReshaped(), m.panes.watch.waitCmd())
		}
		// The frame is drawn by the render that follows this Update.
		return m, m.panes.watch.waitCmd()

	case paneTickMsg:
		if m.mode != modePanes || m.panes == nil {
			return m, nil // stop ticking: the Inbox costs what it always did
		}
		m.paneTicks++
		if m.paneTicks%paneSyncEvery == 0 {
			m.panes.sync(context.Background())
			// An agent started or ended, so the tiles moved: tell each one its
			// new size.
			if resize := m.resizeIfReshaped(); resize != nil {
				return m, tea.Batch(resize, m.paneTickCmd())
			}
		}
		return m, m.paneTickCmd()

	case paneMsg:
		if m.panes != nil {
			if msg.Err != nil {
				// Keep the remedy visible on an 80-column status row.
				switch {
				case errors.Is(msg.Err, session.ErrLastWorkspace):
					m.panes.status = "keep one workspace"
				case errors.Is(msg.Err, session.ErrWorkspaceNotEmpty):
					m.panes.status = "move or close panes"
				default:
					m.panes.status = msg.Verb + " failed: " + startFailure(msg.Err)
				}
				m.panes.scr.dirty = true
				m.panes.lastFrame = ""
			} else if msg.reported != ([2]int{}) && !m.panes.grid {
				// A resize measured before a workspace switch can finish
				// last. Compare the shape below with what actually arrived.
				m.panes.sentSize = msg.reported
			} else if msg.Verb != "resize" {
				// A resize is hv's own bookkeeping, sent after most actions;
				// its success must not wipe what that action just said.
				m.panes.status = ""
			}
			if msg.Ended != "" {
				// The last pane of an agent was closed, and the session with it.
				// Showing its empty husk ("session has no panes") was a dead end;
				// the list is where the user goes next anyway.
				m.sessions = dropSession(m.sessions, msg.Ended)
				delete(m.owned, string(msg.Ended))
				m.mergeOwned()
				if !m.panes.grid && m.panes.sid == msg.Ended {
					m.leavePanes()
					m.status = "closed " + msg.Name
					return m, tea.Batch(m.ownersCmd(), m.scanCmd())
				}
				m.panes.sync(context.Background())
				return m, tea.Batch(m.ownersCmd(), m.resizeCmd(m.width, m.height))
			}
			// A mutation invalidates the shape: re-read now rather than waiting
			// out paneSyncEvery, so the screen agrees with what the user did.
			m.panes.sync(context.Background())
			return m, m.resizeIfReshaped()
		}
		return m, nil

	case restartMsg:
		return m, m.applyRestart(msg)

	case restoredMsg:
		m.restoring = false
		m.status = msg.summary()
		if msg.failed == 0 {
			m.lost = nil
			if err := roster.Forget(); err != nil {
				m.status += " (could not clear the list: " + err.Error() + ")"
			}
		}
		return m, tea.Batch(m.ownersCmd(), m.scanCmd())

	case projectsMsg:
		m.projList, m.projLoading = msg.list, false
		if m.projIdx >= len(m.shownProjects()) {
			m.projIdx = 0
		}
		return m, nil

	case scrollMsg:
		if m.panes != nil {
			m.panes.setScroll(msg)
		}
		return m, nil

	case paneSessionMsg:
		if m.panes != nil {
			if msg.Err != nil {
				m.panes.status = msg.Err.Error()
			} else if msg.ID != "" {
				m.enterPanes(msg.ID)
				return m, m.resizeCmd(m.width, m.height)
			}
		}
		return m, nil

	case newSessionMsg:
		if msg.Err != nil {
			// Stay in the Inbox and say so. A create that failed has no pane to
			// drop into, and a Console that swapped to an empty pane view on a
			// failure would be a dead end the user cannot read.
			m.status = "cannot start: " + startFailure(msg.Err)
			return m, nil
		}
		m.status = "started " + m.newSessionLabel(msg)
		// Index it now rather than waiting out the poll: until ownersCmd runs,
		// the Inbox's own `enter` on this row would take the Phase 1 handoff
		// path for a session hv owns.
		m.owned[string(msg.ID)] = msg.ID
		if msg.Name != "" {
			m.owned[msg.Name] = msg.ID
		}
		// And give it its tab now. Until the next poll the strip, alt+number
		// and ctrl+pgdown did not know it existed: alt+1 from a brand-new
		// second agent went to the first one, and ctrl+pgdown did nothing.
		if !hasSession(m.sessions, msg.ID) {
			m.setSessions(append(m.sessions, session.Info{ID: msg.ID, Name: msg.Name, Created: time.Now()}))
		}
		m.mergeOwned()
		m.enterPanes(msg.ID)
		// Starting the pane tick is this path's job: unlike paneSessionMsg,
		// which arrives while the pane view is already ticking, this one comes
		// from the Inbox where nothing is driving repaints.
		return m, tea.Batch(m.resizeCmd(m.width, m.height), m.paneTickCmd(), m.ownersCmd())

	case ownersMsg:
		m.ownedErr = msg.Err
		if msg.Err == nil || len(msg.Sessions) > 0 {
			owned := make(map[string]session.ID, len(msg.Sessions)*2)
			for _, in := range msg.Sessions {
				indexOwned(owned, in)
			}
			m.owned = owned
			m.setSessions(msg.Sessions)
			m.mergeOwned()
			_, m.focusID = resolveFocus(m.visible(), m.focusID)
		}
		return m, nil

	case tea.MouseMsg:
		if m.mode == modePanes && m.panes != nil {
			act, cmd := m.panes.mouse(msg)
			return m, m.paneOutcome(act, cmd)
		}
		return m.consoleMouse(msg)

	case tea.PasteMsg:
		if m.mode == modePanes && m.panes != nil {
			_, cmd := m.panes.paste(msg.Content)
			return m, cmd
		}
		// A paste into one of the Inbox's text boxes is text. Dropping it, as
		// this used to, means pasting a path into the new-session prompt does
		// nothing at all and says nothing either, which reads as a dead
		// terminal. It is one insertion and never a submit: a newline in a
		// pasted path must not accept the box, so the line breaks are flattened
		// rather than delivered as enter.
		if m.mode == modeFilter || m.mode == modePrompt {
			return m.insertText(flattenPaste(msg.Content))
		}
		if m.mode == modeProjects {
			m.projQuery += flattenPaste(msg.Content)
			m.projIdx = 0
		}
		return m, nil

	case tickMsg:
		cmds := []tea.Cmd{m.scanCmd(), m.tickCmd()}
		if m.panes != nil {
			cmds = append(cmds, m.ownersCmd())
		}
		return m, tea.Batch(cmds...)

	case notifyHealthMsg:
		m.noteHealth(msg) // notify.go
		return m, nil

	case scanMsg:
		res := scanResult(msg)
		m.scanErr = res.Err
		// Degrade rule: adopt a new fleet only when we got one. An errored poll
		// that returned nothing leaves the last good screen alone.
		if res.Err == nil || len(res.Items) > 0 {
			m.items = res.Items
			m.counts = res.Count
			m.usage = res.Usage
			m.lastOK = res.At
			m.synth = nil
			m.worktrees = map[string]*worktree.Worktree{}
			m.applyAsides(res.At) // aside.go
			m.mergeOwned()
		}
		// Re-pin: resolveFocus keeps the same ID if it is still there.
		_, id := resolveFocus(m.visible(), m.focusID)
		m.focusID = id
		// A poll also re-reads the focused session's tail, so a background
		// session that is actively printing does not sit stale in the preview
		// until the user moves focus away and back.
		return m, tea.Batch(m.syncLogs(true), m.notifyScan(res.At)) // notify.go

	case logsMsg:
		// Ignore a late reply for a session we have since moved off.
		if msg.ID != m.logID {
			return m, nil
		}
		m.logText, m.logErr = msg.Text, msg.Err
		return m, nil

	case actionMsg:
		return m, m.applyAction(msg)

	case peekMsg:
		m.applyPeek(msg)
		return m, nil

	case answeredMsg:
		return m, m.applyAnswered(msg)

	case tea.KeyPressMsg:
		// Panes first, and unconditionally. In the pane view every key except
		// the prefix belongs to the agent; letting mapKey see one would hand hv
		// a keystroke the agent needed, and `q` would quit the Console out from
		// under a running session.
		if m.mode == modePanes && m.panes != nil {
			if m.panes.ws == nil {
				if cmd, ok := m.directKey(msg.String()); ok {
					return m, cmd
				}
			}
			act, cmd := m.panes.key(msg)
			return m, m.paneOutcome(act, cmd)
		}
		if m.mode == modeList && !m.attaching {
			if cmd, ok := m.consoleTabKey(msg.String()); ok {
				return m, cmd
			}
		}
		return m.handleKey(msg)
	}
	return m, nil
}

// resizeCmd reports this client's viewport to the Manager, off the render path.
// resizeIfReshaped reports the viewport again when the layout's shape changed
// what it should be: a split, a close or a zoom changes how many borders the
// view draws across and down, and so the size the agents must be told (see
// drawSize). Without this an agent kept the size it had before the split, and
// its right-most column was drawn under the new border until the next attach.
func (m *model) resizeIfReshaped() tea.Cmd {
	pv := m.panes
	if pv == nil || pv.mgr == nil || m.mode != modePanes || pv.w < 1 || pv.h < 1 {
		return nil
	}
	if pv.grid {
		if pv.gridStale() {
			return m.resizeCmd(m.width, m.height)
		}
		return nil
	}
	pv.buildSlots() // the slot table from the Info sync just read
	if cols, rows := pv.drawSize(m.width, m.height); [2]int{cols, rows} == pv.sentSize {
		return nil
	}
	return m.resizeCmd(m.width, m.height)
}

func (m *model) resizeCmd(w, h int) tea.Cmd {
	if m.panes == nil {
		return nil
	}
	pv := m.panes
	// Computed HERE, on the Update goroutine, because it reads the slot table
	// that the render path owns. See paneView.drawSize for why the reported
	// size is not the terminal's size.
	if pv.grid {
		return pv.gridResizeCmd()
	}
	cols, rows := pv.drawSize(w, h)
	pv.sentSize = [2]int{cols, rows}
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = paneMsg{Verb: "resize", Err: fmt.Errorf("resize unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return paneMsg{Verb: "resize", Err: pv.reportSize(ctx, cols, rows), reported: [2]int{cols, rows}}
	}
}

func (m *model) applyAction(msg actionMsg) tea.Cmd {
	switch {
	case msg.Err != nil:
		m.status = fmt.Sprintf("%s failed: %v", msg.Verb, msg.Err)
	case msg.Verb == "new" && msg.NewID != "":
		m.status = "started " + msg.NewID
		m.focusID = msg.NewID // pin the new session straight away
	default:
		m.status = msg.Verb + " ok"
	}
	if msg.Verb == "attach" {
		m.attaching = false
	}
	// Any mutation invalidates the fleet: re-scan now rather than waiting out the
	// poll, so the screen agrees with what the user just did.
	return m.scanCmd()
}

// refreshLogs asks for the focused session's tail when focus has moved to a
// different session, and clears the pane when it has moved to one we cannot read.
func (m *model) refreshLogs() tea.Cmd { return m.syncLogs(false) }

// syncLogs keeps the preview pane pointed at the focused session.
//
// Moving focus clears the pane first, because showing one session's output under
// another session's header is a lie. A repoll (force) keeps the text that is
// already there until the new tail arrives, so the pane does not blink through
// "(no output yet)" twice a second.
func (m *model) syncLogs(force bool) tea.Cmd {
	it, ok := focusedItem(m.visible(), m.focusID)
	if !ok {
		m.logID, m.logText, m.logErr = "", "", nil
		m.peek = nil
		return nil
	}
	if it.Session.ID == m.logID {
		if !force {
			return nil
		}
		return tea.Batch(m.logsCmd(it.Session), m.peekCmd(it))
	}
	m.logID, m.logText, m.logErr = it.Session.ID, "", nil
	return tea.Batch(m.logsCmd(it.Session), m.peekCmd(it))
}

func (m *model) handleKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// While the terminal is handed off, keystrokes belong to the child.
	if m.attaching {
		return m, nil
	}
	if m.mode == modeSettings {
		return m.handleSettingsKey(key.String())
	}
	if m.mode == modePrompt && m.handleAgentPickKey(key.String()) {
		return m, nil
	}
	cmd := mapKey(key.String(), key.Key().Text, m.mode)
	switch cmd.Action {
	case actRestore:
		if len(m.lostShown()) > 0 {
			return m, m.restoreCmd()
		}
		return m, nil
	case actForget:
		if len(m.lostShown()) > 0 {
			n := len(m.lost)
			m.lost = nil
			m.status = fmt.Sprintf("forgot %d agent(s) from last time", n)
			if err := roster.Forget(); err != nil {
				m.status = "could not forget them: " + err.Error()
			}
		}
		return m, nil
	}
	if m.mode == modeProjects {
		return m.handleProjectsKey(cmd)
	}
	if m.mode == modeAnswer {
		return m, m.answerKey(cmd)
	}
	items := m.visible()
	// The status line is where the key hint lives, and a status used to stay
	// there until esc: after the first "started api" the footer never showed
	// a key again. A message is news for one keystroke; the action this key
	// takes can write a new one.
	if m.mode == modeList && cmd.Action != actNone {
		m.status = ""
	}

	switch cmd.Action {
	case actQuit:
		return m, tea.Quit

	case actWaiting:
		id, ok := firstWaitingRow(items)
		if !ok {
			m.status = "nothing is waiting on you"
			return m, nil
		}
		m.focusID = id
		return m, tea.Batch(m.refreshLogs(), m.activate())

	case actUp:
		m.focusID = moveFocus(items, m.focusID, -1)
		return m, m.refreshLogs()
	case actDown:
		m.focusID = moveFocus(items, m.focusID, 1)
		return m, m.refreshLogs()
	case actTop:
		m.focusID = moveFocus(items, m.focusID, -len(items))
		return m, m.refreshLogs()
	case actBottom:
		m.focusID = moveFocus(items, m.focusID, len(items))
		return m, m.refreshLogs()

	case actMark:
		if id, ok := markFor(items, cmd.Mark); ok {
			m.focusID = id
			return m, m.refreshLogs()
		}
		m.status = fmt.Sprintf("no row %d", cmd.Mark)
		return m, nil

	case actActivate:
		return m, m.activate()

	case actAnswer:
		return m, m.startAnswer(items)

	case actAck:
		return m, m.toggleAside(items, 0) // aside.go
	case actSnooze:
		return m, m.toggleAside(items, snoozeShort)
	case actSnoozeLong:
		return m, m.toggleAside(items, snoozeLong)

	case actOverseer:
		return m, m.toggleOverseer() // overseer.go
	case actOverseerFocus:
		if _, shown := m.overseerRect(); shown {
			m.focusOverseer(true)
		} else {
			m.status = "the overseer panel is closed: ` opens it"
		}
		return m, nil

	case actNew:
		m.mode, m.prompt = modePrompt, ""
		m.resetAgentPick()
		return m, nil

	case actProjects:
		return m, m.openProjects()

	case actSettings:
		m.openSettings()
		return m, nil

	case actStop:
		it, ok := focusedItem(items, m.focusID)
		if !ok || !m.haveRunner() {
			return m, nil
		}
		s := it.Session
		m.status = "stopping " + rowLabel(s) + "..."
		return m, m.runnerCmd("stop", s.ID, func(ctx context.Context) (string, error) {
			return "", m.runner.Stop(ctx, s)
		})

	case actRespawn:
		it, ok := focusedItem(items, m.focusID)
		if !ok {
			return m, nil
		}
		// An agent hv runs is restarted in its own pane (restart.go); only a
		// background agent goes through the Runner's respawn.
		if sid, mine := m.ownedSession(it.Session); mine && m.ownsPanes() {
			if cmd, done := m.restartFromList(sid); done {
				return m, cmd
			}
		}
		if !m.haveRunner() {
			return m, nil
		}
		s := it.Session
		m.status = "respawning " + rowLabel(s) + "..."
		return m, m.runnerCmd("respawn", s.ID, func(ctx context.Context) (string, error) {
			return "", m.runner.Respawn(ctx, s)
		})

	case actFilter:
		m.mode = modeFilter
		return m, nil

	case actClear:
		if m.filter != "" {
			m.filter = ""
			_, id := resolveFocus(m.visible(), m.focusID)
			m.focusID = id
			return m, m.refreshLogs()
		}
		m.status = ""
		return m, nil

	case actGroup:
		m.grouped = !m.grouped
		return m, nil

	case actGrid:
		if !m.ownsPanes() || len(m.sessions) == 0 {
			m.status = "no agents to show yet: press o to open a project"
			return m, nil
		}
		var id session.ID
		if it, ok := focusedItem(m.visible(), m.focusID); ok {
			id, _ = m.ownedSession(it.Session)
		}
		m.enterGrid(id)
		return m, tea.Batch(m.resizeCmd(m.width, m.height), m.paneTickCmd())

	case actHelp:
		if m.mode == modeHelp {
			m.mode = modeList
		} else {
			m.mode = modeHelp
		}
		return m, nil

	case actRefresh:
		return m, m.scanCmd()

	case actTextRune:
		return m.insertText(cmd.Text)

	case actTextBackspace:
		if m.mode == modeFilter {
			m.filter = trimLastRune(m.filter)
			_, id := resolveFocus(m.visible(), m.focusID)
			m.focusID = id
			return m, m.refreshLogs()
		}
		m.prompt = trimLastRune(m.prompt)
		return m, nil

	case actTextAccept:
		if m.mode == modeFilter {
			m.mode = modeList
			return m, nil
		}
		prompt := m.prompt
		m.mode, m.prompt = modeList, ""
		// A Console with a Manager creates a session hv OWNS, so `n` and
		// `hv new` are the same door; see newsession.go for what the typed text
		// becomes and where the session starts. Without a Manager this is the
		// Phase 1 Inbox, which can only observe, and the Runner path below is
		// the only thing it has.
		if m.ownsPanes() {
			dir := m.newSessionDir()
			cmd := m.pickedCommand()
			m.pick = agentPick{}
			m.status = "starting " + strings.Join(cmd, " ") + " in " + dir + "..."
			return m, m.newHVSessionCmdWith(strings.TrimSpace(prompt), dir, cmd)
		}
		if !m.haveRunner() {
			return m, nil
		}
		cwd, err := os.Getwd()
		if err != nil {
			cwd = "."
		}
		m.status = "starting an agent in " + cwd + "..."
		return m, m.runnerCmd("new", "", func(ctx context.Context) (string, error) {
			return m.runner.New(ctx, cwd, prompt)
		})

	case actTextCancel:
		if m.mode == modeFilter {
			m.mode, m.filter = modeList, ""
			_, id := resolveFocus(m.visible(), m.focusID)
			m.focusID = id
			return m, m.refreshLogs()
		}
		m.mode, m.prompt = modeList, ""
		return m, nil
	}
	return m, nil
}

// activate is enter: attach a background session, jump to an interactive one that
// lives in a tmux pane, and explain itself when neither is possible. Validation
// lives in the Runner too; doing it here as well is what keeps the status bar
// honest instead of surfacing "No job matching".
func (m *model) activate() tea.Cmd {
	it, ok := focusedItem(m.visible(), m.focusID)
	if !ok {
		return nil
	}
	s := it.Session
	// A session hv owns gets its panes rendered in place. Handing the terminal
	// away for one of those would mean hv emulating nothing and the user losing
	// the Console, which is the regression roadmap item 2b warns about.
	if sid, ok := m.ownedSession(s); ok {
		m.status = "attached to " + m.label(s)
		m.enterPanes(sid)
		return tea.Batch(m.resizeCmd(m.width, m.height), m.paneTickCmd())
	}
	// Everything else is a handoff or a jump, and both go through the Runner.
	if !m.haveRunner() {
		return nil
	}
	switch {
	case s.Kind == fleet.KindBackground && s.Attachable:
		m.attaching = true
		m.status = "attaching to " + m.label(s) + "..."
		return m.attachCmd(s)
	case s.TmuxTarget != "":
		m.status = "jumping to " + s.TmuxTarget + "..."
		return m.runnerCmd("jump", s.ID, func(ctx context.Context) (string, error) {
			return "", m.runner.Jump(ctx, s)
		})
	default:
		m.status = "that agent lives in another terminal window, so hv cannot open it — start one with n and hv owns it"
		return nil
	}
}

// firstWaitingRow is the agent that has waited on the user longest: the first
// waiting row, since the Inbox ranks the longest wait first. `w` in the list
// opens it whatever row is selected. It used to open the next waiting row
// AFTER the selection, so with the cursor on the top waiting agent — where it
// sits after alt+0 from that agent — `w` skipped the agent that had waited
// longest and the user answered a different prompt than the one they meant
// to. Walking from one waiting agent to the next is alt+w inside an agent.
func firstWaitingRow(items []rank.Item) (string, bool) {
	for _, it := range items {
		if it.Bucket == rank.BucketBlocked {
			return it.Session.ID, true
		}
	}
	return "", false
}

// haveRunner reports whether there is anything to act through, and says so in
// the status bar when there is not. Without it a nil Runner would reach a method
// call inside a tea.Cmd goroutine and surface as "invalid memory address" in the
// status bar, which tells the user nothing.
func (m *model) haveRunner() bool {
	if m.runner != nil {
		return true
	}
	m.status = "no runner configured: this console is read-only"
	return false
}

// insertText appends to whichever text box is open. One function, so a typed
// character and a pasted one cannot diverge: the filter has to re-pin focus
// after every change, and a path that forgot to would let the selection move
// under the hand (ui.go brief item 2).
func (m *model) insertText(s string) (tea.Model, tea.Cmd) {
	if s == "" {
		return m, nil
	}
	if m.mode == modeFilter {
		m.filter += s
		_, id := resolveFocus(m.visible(), m.focusID)
		m.focusID = id
		return m, m.refreshLogs()
	}
	m.prompt += s
	return m, nil
}

// flattenPaste turns a pasted block into one line. The Inbox's boxes are one
// line each, and a control character written into one would corrupt the frame
// it is rendered in.
func flattenPaste(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func trimLastRune(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	return string(r[:len(r)-1])
}

// rowLabel is the short human name for a session: its name, else the last path
// element of its cwd, else its ID.
func rowLabel(s fleet.Session) string {
	if s.Name != "" {
		return s.Name
	}
	if s.CWD != "" {
		if i := strings.LastIndexAny(s.CWD, `/\`); i >= 0 && i+1 < len(s.CWD) {
			return s.CWD[i+1:]
		}
		return s.CWD
	}
	return s.ID
}

// worktreeOf is the worktree hv made that a session runs in, or nil. It reads
// a few small files, once per directory per scan.
func (m *model) worktreeOf(cwd string) *worktree.Worktree {
	if cwd == "" {
		return nil
	}
	if w, seen := m.worktrees[cwd]; seen {
		return w
	}
	if m.worktrees == nil {
		m.worktrees = map[string]*worktree.Worktree{}
	}
	var got *worktree.Worktree
	if w, ok := worktree.Of(cwd); ok {
		got = &w
	}
	m.worktrees[cwd] = got
	return got
}

// withBranch adds a worktree agent's branch to its row name, when the whole
// of both fits in width: two agents on one repository are told apart by it.
func withBranch(name string, w *worktree.Worktree, width int) string {
	if w == nil || w.Branch == "" {
		return name
	}
	full := name + " (" + w.Branch + ")"
	if displayWidth(full) > width {
		return name
	}
	return full
}
