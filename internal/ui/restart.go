package ui

// restart.go — bringing an agent that exited back, where it was.
//
// An agent that exits (it crashed, the user typed /exit, its CLI updated
// itself) leaves its pane on screen with the reason, which is right: the last
// frame of a crash is evidence. What was missing was the way forward. The only
// key the dead pane offered was "close", after which the user had to remember
// which folder it was in and which agent it was, and start it again by hand.
//
// `r` does that in one key, from the agent's row in the list and from inside
// its pane. It runs the same agent in the same folder and, like `hv restore`,
// continues its last conversation where the agent has a way to (the plan and
// the fallback are internal/roster's and internal/agents', not a second copy
// here). The new agent takes the dead pane's place in the same session, so the
// tab keeps its number and the layout keeps its shape.

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
)

// restartMsg reports a finished restart.
type restartMsg struct {
	// sid is the session the agent now runs in. It is the session it was in,
	// unless the dead pane could not be replaced in place and the agent was
	// started in a session of its own (see restartAgent).
	sid  session.ID
	was  session.ID
	name string
	cmd  []string
	err  error
	// open asks for the agent's pane once it is back: a restart from the list
	// is a request to get back to work in it.
	open bool
}

// exitedPane is the pane of a session to restart: the focused one if it has
// exited, else the first one that has.
func exitedPane(in session.Info) (session.PaneInfo, bool) {
	for _, p := range in.Panes {
		if p.ID == in.Focused && p.Exited {
			return p, true
		}
	}
	for _, p := range in.Panes {
		if p.Exited {
			return p, true
		}
	}
	return session.PaneInfo{}, false
}

// paneStarter is roster.Starter for one dead pane: Start puts the agent in a
// new pane split from the dead one and then closes the dead one, so the new
// pane inherits its rectangle. Each Start replaces whatever the previous one
// made, which is what roster.Bring's fallback (continue failed at once, start
// fresh) needs, so Discard has nothing to do.
type paneStarter struct {
	mgr  session.Manager
	sid  session.ID
	dir  string
	old  session.PaneID // the pane the next Start replaces
	made bool           // a Start has created a pane
}

func (s *paneStarter) Start(ctx context.Context, cmd []string) error {
	p, err := s.mgr.NewPane(ctx, s.sid, session.PaneSpec{
		Target: s.old, Command: cmd, Dir: s.dir, Split: layout.Columns,
	})
	if err != nil {
		return err
	}
	s.made = true
	if err := s.mgr.ClosePane(ctx, s.sid, s.old); err != nil {
		return err
	}
	s.old = p.ID
	// Best effort: the agent is running either way, and a restart that
	// reported failure over a focus would send the user to start it twice.
	_ = s.mgr.Focus(ctx, s.sid, p.ID)
	return nil
}

func (s *paneStarter) Exited(ctx context.Context) (bool, error) {
	in, err := s.mgr.Get(ctx, s.sid)
	if err != nil {
		return true, nil
	}
	for _, p := range in.Panes {
		if p.ID == s.old {
			return p.Exited, nil
		}
	}
	return true, nil
}

func (s *paneStarter) Discard(context.Context) error { return nil }

// restartAgent starts the agent of one dead pane again and returns the command
// it ended up running and the session it runs in.
//
// In place first. When the dead pane is the session's only one and could not
// be split (a Manager that refuses, a pane too small to divide), the agent is
// started in a fresh session of the same name instead: a restart that worked
// in a new tab beats one that did not work.
func restartAgent(ctx context.Context, mgr session.Manager, in session.Info, p session.PaneInfo, cols, rows int) ([]string, session.ID, error) {
	if len(p.Command) == 0 {
		return nil, "", errors.New("hv does not know what this pane ran")
	}
	name := in.Name
	if name == "" {
		name = string(in.ID)
	}
	e := roster.Entry{Name: name, Dir: p.Dir, Command: append([]string(nil), p.Command...)}
	ps := &paneStarter{mgr: mgr, sid: in.ID, dir: p.Dir, old: p.ID}
	cmd, err := roster.Bring(ctx, e, ps)
	if err == nil || ps.made || totalPanes(in) > 1 {
		return cmd, in.ID, err
	}
	if kerr := mgr.Kill(ctx, in.ID); kerr != nil {
		return cmd, in.ID, err
	}
	ms := &mgrStarter{mgr: mgr, e: e, cols: cols, rows: rows}
	cmd, err = roster.Bring(ctx, e, ms)
	return cmd, ms.id, err
}

// restartCmd restarts the dead agent of session in, off the Update goroutine.
// cols and rows are only used if it has to start a new session.
func restartCmd(mgr session.Manager, in session.Info, p session.PaneInfo, cols, rows int, open bool) tea.Cmd {
	name := in.Name
	if name == "" {
		name = string(in.ID)
	}
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = restartMsg{was: in.ID, name: name, err: fmt.Errorf("restart unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), newSessionTimeout+roster.FallbackGrace+5*time.Second)
		defer cancel()
		cmd, sid, err := restartAgent(ctx, mgr, in, p, cols, rows)
		return restartMsg{sid: sid, was: in.ID, name: name, cmd: cmd, err: err, open: open}
	}
}

// restartFromList is `r` on a row of the list: restart the agent if it is an
// hv agent that has exited. It reports whether the row was one of hv's, so a
// row that is not falls through to the background agent's respawn.
func (m *model) restartFromList(sid session.ID) (tea.Cmd, bool) {
	var in session.Info
	found := false
	for _, s := range m.sessions {
		if s.ID == sid {
			in, found = s, true
		}
	}
	if !found {
		return nil, false
	}
	p, ok := exitedPane(in)
	if !ok {
		m.status = labelOf(in) + " is still running: r restarts an agent after it has exited"
		return nil, true
	}
	cols, rows := m.panes.drawSize(m.width, m.height)
	m.status = "restarting " + labelOf(in) + "..."
	return restartCmd(m.panes.mgr, in, p, cols, rows, true), true
}

// restartFocused is `r` inside an agent whose program has exited.
func (pv *paneView) restartFocused(cols, rows int) tea.Cmd {
	if pv.mgr == nil {
		return nil
	}
	sid, _ := pv.target()
	s, ok := pv.slot(pv.focused())
	if !ok || !s.info.Exited {
		pv.status = "this agent is still running: r restarts one after it has exited"
		pv.scr.dirty = true
		return nil
	}
	in := pv.info
	if pv.grid {
		for _, g := range pv.gridList {
			if g.ID == sid {
				in = g
			}
		}
	}
	in.ID = sid
	pv.status = "restarting " + labelOf(in) + "..."
	pv.scr.dirty = true
	return restartCmd(pv.mgr, in, s.info, cols, rows, false)
}

// isRestartKey reports whether a key pressed in a dead pane restarts it. The
// agent is gone, so plain keys have nowhere else to go; r and enter are the two
// a user reaches for.
func isRestartKey(key string) bool { return key == "r" || key == "enter" }

// labelOf is a session's name, else its id.
func labelOf(in session.Info) string {
	if in.Name != "" {
		return in.Name
	}
	return string(in.ID)
}

// applyRestart folds a finished restart into the Console.
func (m *model) applyRestart(msg restartMsg) tea.Cmd {
	say := func(s string) {
		if m.mode == modePanes && m.panes != nil {
			m.panes.status = s
			m.panes.scr.dirty = true
		} else {
			m.status = s
		}
	}
	if msg.err != nil {
		say("restart failed: " + startFailure(msg.err))
		return tea.Batch(m.ownersCmd(), m.scanCmd())
	}
	// Said last: opening the pane view clears its status line.
	// The agent kind, not argv: on Windows argv[0] is a long interpreter path.
	defer say("restarted " + msg.name + " · " + agentKind(msg.cmd))
	if msg.sid != "" && msg.sid != msg.was {
		m.sessions = dropSession(m.sessions, msg.was)
		delete(m.owned, string(msg.was))
		m.owned[string(msg.sid)] = msg.sid
		if !hasSession(m.sessions, msg.sid) {
			m.setSessions(append(m.sessions, session.Info{ID: msg.sid, Name: msg.name, Created: time.Now()}))
		}
		m.mergeOwned()
	}
	cmds := []tea.Cmd{m.ownersCmd(), m.scanCmd()}
	switch {
	case m.panes == nil:
	case msg.open && m.mode != modePanes:
		m.enterPanes(msg.sid)
		cmds = append(cmds, m.resizeCmd(m.width, m.height), m.paneTickCmd())
	case m.mode == modePanes && !m.panes.grid && m.panes.sid == msg.was && msg.sid != msg.was:
		m.enterPanes(msg.sid)
		cmds = append(cmds, m.resizeCmd(m.width, m.height))
	case m.mode == modePanes:
		m.panes.sync(context.Background())
		m.panes.full = true
		cmds = append(cmds, m.resizeCmd(m.width, m.height))
	}
	return tea.Batch(cmds...)
}
