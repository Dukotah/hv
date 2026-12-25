// Package roster remembers which agents were running, so they can be brought
// back after the daemon stops.
//
// Panes are children of the daemon. When it dies — a reboot, a crash, a forced
// kill, or on Windows simply installing a new build — every agent in it dies
// too, and until now hv then came up empty with nothing to say about what had
// been there. An agent's conversation is not lost when that happens: Claude
// Code, Codex and most other agents keep it on disk, per directory. What was
// lost was only the list of which directories had an agent in them. That list
// is what this keeps.
//
// The daemon writes the live roster as sessions come and go. When a daemon
// starts and finds a roster with agents in it, the daemon before it did not
// shut those agents down itself, so they are moved aside as "lost" and offered
// back: `hv restore`, or R in the Console.
package roster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/atomicio"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/session"
)

// DirEnv overrides where the roster files live, for tests.
const DirEnv = "HV_ROSTER_DIR"

// Entry is one session: enough to start it again where it was.
//
// The fields from Name to Rows describe the session's first pane, and are all
// a session with one pane has. A session split into several panes also has
// Panes and Layout. The fields after Command were added later and are
// optional: a roster written before them loads with them empty, and restore
// then does what it did then. An hv that predates Panes reads such an entry as
// its first pane alone.
type Entry struct {
	Name    string   `json:"name"`
	Dir     string   `json:"dir"`
	Command []string `json:"command"`
	// SessionID is the conversation the agent was in, when hv knew it (see
	// sessionIDs). Restore resumes that conversation by id rather than the
	// folder's most recent one.
	SessionID string `json:"session_id,omitempty"`
	// PID and Started are the agent process and its start time, so restore
	// can wait for that process to be gone before starting its successor: a
	// conversation still held open by the old process is one Claude Code
	// reopens as a copy.
	PID     int   `json:"pid,omitempty"`
	Started int64 `json:"started,omitempty"`
	// Cols and Rows are the size the session had: for one pane, the pane's.
	// Restore starts it at that size: the command restoring it may have no
	// terminal to measure, and an agent started at the daemon's default draws
	// for a window it is not in until a Console attaches and resizes it.
	// (Before Panes existed this was the first pane's size, even in a split.)
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
	// Panes is every pane of a session that had more than one, first pane
	// included, in layout order. Empty for a one-pane session.
	Panes []Pane `json:"panes,omitempty"`
	// Layout is the tree Panes sit in: splits, orientations, ratios, focus
	// and zoom, as layout.Tree.EncodeTree writes it. Its leaf ids are the
	// panes' IDs. Nil for a one-pane session, and when the daemon did not
	// report its tree; restore then puts the panes side by side.
	Layout *layout.WorkspaceDoc `json:"layout,omitempty"`
	// Origin is what started the session ("up:<file>" for `hv up`), carried
	// so a restored session is still the one that file started and `hv down`
	// still finds it. Empty for a person's session.
	Origin string `json:"origin,omitempty"`
}

// Pane is one pane of a split session: the same facts Entry keeps for a
// session's first pane, plus the leaf id that places it in Entry.Layout.
type Pane struct {
	ID        layout.ID `json:"id"`
	Dir       string    `json:"dir"`
	Command   []string  `json:"command"`
	SessionID string    `json:"session_id,omitempty"`
	PID       int       `json:"pid,omitempty"`
	Started   int64     `json:"started,omitempty"`
	Cols      int       `json:"cols,omitempty"`
	Rows      int       `json:"rows,omitempty"`
}

// Size is the size to start the agent at: the one it had, when the roster
// knows it, else cols and rows. A half-known size is not known.
func (e Entry) Size(cols, rows int) (int, int) {
	if e.Cols > 0 && e.Rows > 0 {
		return e.Cols, e.Rows
	}
	return cols, rows
}

// FileVersion is the roster format this build writes. Files from v0.2.0 and
// earlier have no version, and read as version 0: the same fields, without
// Panes and Layout. Every version since only adds optional fields, so a file
// from a newer hv is read too, for the fields this build knows.
const FileVersion = 2

type file struct {
	Version int       `json:"version,omitempty"`
	Saved   time.Time `json:"saved"`
	Agents  []Entry   `json:"agents"`
}

func dir() (string, error) {
	d := dirPath()
	return d, os.MkdirAll(d, 0o700)
}

// dirPath is where the roster files live, without creating it.
func dirPath() string {
	if v := strings.TrimSpace(os.Getenv(DirEnv)); v != "" {
		return v
	}
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "hv")
}

// path names a roster file. A daemon run under HV_INSTANCE keeps its own, so a
// test daemon can never offer to "restore" over the real one.
func path(kind string) (string, error) {
	d, err := dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, fileName(kind)), nil
}

func fileName(kind string) string {
	name := kind
	if inst := strings.TrimSpace(os.Getenv(daemon.InstanceEnv)); inst != "" {
		name += "-" + filepath.Base(inst)
	}
	return name + ".json"
}

// Inspect reports, for `hv doctor`, how many agents `hv restore` would bring
// back and the file that says so. Unlike [Lost] it creates nothing and it
// does not hide a broken file: a missing file is no agents, but one that
// cannot be read or parsed is an error, because restore would silently offer
// nothing.
//
// daemonRunning says whether a daemon is up. With none, the agents the last
// one was running are still in the live roster: the next daemon to start
// (`hv restore` starts one) moves them to the lost list, replacing whatever
// was there (Rotate). So they are what restore would use, and are counted,
// with live true (#107). With a daemon up, the live roster is its running
// agents and only the lost list counts.
func Inspect(daemonRunning bool) (n int, live bool, file string, err error) {
	if !daemonRunning {
		file = filepath.Join(dirPath(), fileName("roster"))
		n, err = countFile(file)
		if err != nil || n > 0 {
			return n, true, file, err
		}
	}
	file = filepath.Join(dirPath(), fileName("roster-lost"))
	n, err = countFile(file)
	return n, false, file, err
}

// countFile is how many agents a roster file lists; a missing file is none.
func countFile(file string) (int, error) {
	raw, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var f struct {
		Agents []Entry `json:"agents"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, err
	}
	return len(f.Agents), nil
}

func read(kind string) []Entry {
	p, err := path(kind)
	if err != nil {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var f file
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	return f.Agents
}

func write(kind string, agents []Entry) error {
	p, err := path(kind)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(file{Version: FileVersion, Saved: time.Now().UTC(), Agents: agents}, "", "  ")
	if err != nil {
		return err
	}
	return atomicio.WriteFile(p, raw, 0o600)
}

// FromSessions is the roster for a session list: one entry per session that
// still has a live pane, with every live pane in it. An agent the user exited
// is not something to bring back; a split pane that exited is left out of the
// recorded layout, as closing it would have.
func FromSessions(list []session.Info) []Entry {
	out := make([]Entry, 0, len(list))
	for _, in := range list {
		if e, ok := fromInfo(in); ok {
			out = append(out, e)
		}
	}
	return settle(annotate(out))
}

// FromDaemon is FromSessions for the list a daemon client is given.
func FromDaemon(list []daemon.SessionInfo) []Entry {
	conv := make([]session.Info, 0, len(list))
	for _, in := range list {
		si := session.Info{ID: session.ID(in.ID), Name: in.Name, Origin: in.Origin, Focused: session.PaneID(in.Focused)}
		if in.Zoomed != nil {
			si.Zoomed = session.PaneID(*in.Zoomed)
		}
		var sl daemon.SessionLayout
		if daemon.UnmarshalPayload(in.Layout, &sl) == nil && len(sl.Tree) > 0 {
			si.Layout = sl.Tree
		}
		for _, p := range in.Panes {
			dir := p.CWD
			if dir == "" {
				dir = in.CWD
			}
			si.Panes = append(si.Panes, session.PaneInfo{
				ID: session.PaneID(p.ID), Dir: dir, Command: p.Command, Pid: p.PID,
				Cols: p.Cols, Rows: p.Rows, Exited: p.Exited,
			})
		}
		conv = append(conv, si)
	}
	return FromSessions(conv)
}

// fromInfo is one session's entry, with every live pane in Panes (settle
// folds a one-pane entry back into the old shape).
func fromInfo(in session.Info) (Entry, bool) {
	name := in.Name
	if name == "" {
		name = string(in.ID)
	}
	e := Entry{Name: name, Origin: in.Origin}
	live := map[layout.ID]bool{}
	sizes := map[layout.ID][2]int{}
	for _, p := range in.Panes {
		sizes[p.ID] = [2]int{p.Cols, p.Rows}
		if p.Exited || len(p.Command) == 0 {
			continue
		}
		live[p.ID] = true
		e.Panes = append(e.Panes, Pane{
			ID: p.ID, Dir: p.Dir, Command: append([]string(nil), p.Command...),
			PID: p.Pid, Cols: p.Cols, Rows: p.Rows,
		})
	}
	if len(e.Panes) == 0 {
		return Entry{}, false
	}
	e.Cols, e.Rows = e.Panes[0].Cols, e.Panes[0].Rows
	var tree layout.WorkspaceDoc
	if len(in.Layout) == 0 || json.Unmarshal(in.Layout, &tree) != nil || tree.Root == nil {
		return e, true
	}
	// The session's size, worked back from all its panes, dead ones too:
	// they still had their share of it.
	size := func(id layout.ID) (int, int, bool) {
		s, ok := sizes[id]
		return s[0], s[1], ok
	}
	if in.Zoomed != "" {
		if c, r, ok := size(in.Zoomed); ok && c > 0 && r > 0 {
			e.Cols, e.Rows = c, r
		}
	} else if c, r, ok := tree.Root.Size(size, layout.DefaultConstraints.Gap); ok {
		e.Cols, e.Rows = c, r
	}
	root := tree.Root.Prune(func(id layout.ID) bool { return live[id] })
	e.Layout = &layout.WorkspaceDoc{Name: tree.Name, Root: root}
	if live[tree.Focus] {
		e.Layout.Focus = tree.Focus
	} else if live[in.Focused] {
		e.Layout.Focus = in.Focused
	}
	if live[in.Zoomed] {
		e.Layout.Zoom = in.Zoomed
	} else if live[tree.Zoom] {
		e.Layout.Zoom = tree.Zoom
	}
	return e, true
}

// settle copies each entry's first pane into the entry's own fields, which
// are what an older hv reads, and drops Panes and Layout from a session that
// has one pane: it is written exactly as before.
func settle(out []Entry) []Entry {
	for i := range out {
		e := &out[i]
		if len(e.Panes) == 0 {
			continue
		}
		p := e.Panes[0]
		e.Dir, e.Command, e.SessionID, e.PID, e.Started = p.Dir, p.Command, p.SessionID, p.PID, p.Started
		if len(e.Panes) == 1 {
			e.Panes, e.Layout = nil, nil
		}
	}
	return out
}

// PaneList is every pane to bring back, in layout order: Panes, or for a
// one-pane entry (every entry an older hv wrote, too) the entry itself.
func (e Entry) PaneList() []Pane {
	if len(e.Panes) > 0 {
		out := append([]Pane(nil), e.Panes...)
		for i := range out {
			if out[i].ID == "" {
				out[i].ID = layout.ID(fmt.Sprintf("pane%d", i+1))
			}
		}
		return out
	}
	return []Pane{{ID: "pane1", Dir: e.Dir, Command: e.Command, SessionID: e.SessionID, PID: e.PID, Started: e.Started, Cols: e.Cols, Rows: e.Rows}}
}

// Tree is the layout to rebuild, its leaves the ids of PaneList. A recorded
// layout that does not hold together (a hand-edited file, say) is not used;
// a pane the layout does not place is added beside the rest, and a leaf with
// no pane is dropped, so every pane comes back somewhere.
func (e Entry) Tree() layout.WorkspaceDoc {
	panes := e.PaneList()
	has := map[layout.ID]bool{}
	for _, p := range panes {
		has[p.ID] = true
	}
	var wd layout.WorkspaceDoc
	if e.Layout != nil && len(e.Panes) > 0 {
		wd = *e.Layout
		wd.Name = "tree"
		if _, err := layout.FromDoc(layout.Document{Version: layout.Version, Workspaces: []layout.WorkspaceDoc{wd}}); err != nil {
			wd = layout.WorkspaceDoc{}
		}
		wd.Root = wd.Root.Prune(func(id layout.ID) bool { return has[id] })
	}
	placed := map[layout.ID]bool{}
	for _, id := range wd.Root.Leaves() {
		placed[id] = true
	}
	for i, p := range panes {
		if placed[p.ID] {
			continue
		}
		if wd.Root == nil {
			wd.Root = &layout.NodeDoc{ID: p.ID}
			continue
		}
		wd.Root = &layout.NodeDoc{ID: layout.ID(fmt.Sprintf("@added%d", i)), Orient: layout.Columns, Ratio: 0.5, A: wd.Root, B: &layout.NodeDoc{ID: p.ID}}
	}
	if !has[wd.Focus] {
		wd.Focus = ""
	}
	if !has[wd.Zoom] {
		wd.Zoom = ""
	}
	return wd
}

// paneEntry is the one-pane entry for pane p: what Plan, waitGone and the
// background check take. label is its name, which says which pane it is in a
// split session.
func paneEntry(p Pane, label string) Entry {
	return Entry{Name: label, Dir: p.Dir, Command: p.Command, SessionID: p.SessionID, PID: p.PID, Started: p.Started, Cols: p.Cols, Rows: p.Rows}
}

// Save records the agents running now.
func Save(agents []Entry) error { return write("roster", agents) }

// Rotate is called once by a daemon as it starts, before it has any sessions.
// Agents still in the live roster were never shut down by the daemon that wrote
// it, so they become the lost list. An empty live roster leaves an earlier lost
// list alone: two restarts in a row must not throw the offer away.
func Rotate() (int, error) {
	live := read("roster")
	if len(live) == 0 {
		return 0, nil
	}
	if err := write("roster-lost", live); err != nil {
		return 0, err
	}
	return len(live), Save(nil)
}

// Lost is the agents that were running when hv last stopped without shutting
// them down, and that nobody has brought back or dismissed since.
func Lost() []Entry { return read("roster-lost") }

// Forget drops the lost list.
func Forget() error {
	p, err := path("roster-lost")
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Lister is the part of a session manager the watcher needs.
type Lister interface {
	List(ctx context.Context) ([]session.Info, error)
}

// Watch keeps the live roster in step with the manager until ctx ends. It
// polls rather than hooking every mutation: sessions end on their own when an
// agent exits, and a poll sees that too.
//
// The caller must stop it BEFORE shutting sessions down. A roster emptied by
// the daemon's own shutdown would say nothing was running.
func Watch(ctx context.Context, m Lister, every time.Duration, onErr func(error)) {
	last := "\x00"
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		list, err := m.List(lctx)
		cancel()
		if err == nil {
			agents := FromSessions(list)
			sig, _ := json.Marshal(agents)
			if string(sig) != last {
				if err := Save(agents); err == nil {
					last = string(sig)
				} else if onErr != nil {
					onErr(err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ResumeCommand is the command that brings an agent back: the agent's own
// "continue the last conversation" arguments (claude --continue, codex resume
// --last, ...; internal/agents has the table) when hv knows them, and the
// command as it was otherwise. Continue arguments are chosen by the program the
// command runs, so one agent's flag is never handed to another.
//
// Where hv can see an agent's saved conversations it only continues one that
// exists, because asking to continue nothing is an error and the pane would
// open already dead. Where it cannot, see Plan and Bring.
func ResumeCommand(e Entry) []string { return Plan(e).Command }

// Plan is ResumeCommand with the fallback: when the continue arguments could
// not be checked against the agent's saved conversations, Fallback is the
// plain relaunch to use if the continued agent exits at once.
//
// An entry that knows its conversation resumes that one by id, where the agent
// can (agents.ResumeSession); the rest continue the folder's latest as before.
func Plan(e Entry) agents.Resume {
	if e.SessionID != "" {
		return agents.ResumeSession(e.Command, e.Dir, e.SessionID)
	}
	return agents.ResumeFor(e.Command, e.Dir)
}

// Starter is what Bring needs from whoever creates sessions: the daemon client
// for `hv restore`, the session Manager for the Console.
type Starter interface {
	// Start creates the agent's session running cmd.
	Start(ctx context.Context, cmd []string) error
	// Exited reports whether the session's agent has already exited.
	Exited(ctx context.Context) (bool, error)
	// Discard removes the dead session so it can be started again.
	Discard(ctx context.Context) error
}

// FallbackGrace is how long Bring watches an unverified continue before
// trusting it. An agent with nothing to continue fails in well under it; one
// that is continuing a conversation is still drawing its screen.
var FallbackGrace = 3 * time.Second

// Bring starts one lost agent and returns the command it ended up running.
//
// When the plan continues a conversation hv could not check for, it watches
// the new agent for FallbackGrace and, if it has already exited, replaces it
// with the plain command: an agent that comes back fresh beats one that comes
// back dead.
//
// It first waits, up to ExitWait, for the process the entry was recorded from
// to be gone (see waitGone).
func Bring(ctx context.Context, e Entry, s Starter) ([]string, error) {
	waitGone(ctx, e)
	return startPlan(ctx, Plan(e), s)
}

func startPlan(ctx context.Context, plan agents.Resume, s Starter) ([]string, error) {
	if err := s.Start(ctx, plan.Command); err != nil {
		return plan.Command, err
	}
	if len(plan.Fallback) == 0 {
		return plan.Command, nil
	}
	deadline := time.Now().Add(FallbackGrace)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return plan.Command, nil
		case <-time.After(FallbackGrace / 10):
		}
		exited, err := s.Exited(ctx)
		if err != nil {
			return plan.Command, nil
		}
		if exited {
			if err := s.Discard(ctx); err != nil {
				return plan.Command, err
			}
			return plan.Fallback, s.Start(ctx, plan.Fallback)
		}
	}
	return plan.Command, nil
}
