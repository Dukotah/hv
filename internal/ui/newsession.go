package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/session"
)

// The Console's own new-session door.
//
// There used to be two of them, and which one you got depended on how you
// started hv: `hv new` on the command line created a real hv pane, while `n` in
// the Inbox shelled out to `claude --background` through actions.Runner — a
// session hv does not own, with no pane, that hv can only observe. A user
// should not have to know which door they came through, so `n` now creates an
// hv-OWNED session whenever this Console has a Manager to create it in, and
// falls back to the Runner only in the observer-only Inbox (`hv` with no
// daemon), where there is nothing to own a pane.
//
// Three decisions this door forces, stated here because each one is the kind a
// later reader would otherwise have to guess at:
//
//  1. WHAT THE TYPED TEXT IS. Through the Runner it was an initial prompt,
//     because `claude --background "<text>"` takes one. An hv pane runs a
//     COMMAND and nothing else: there is no supported way to hand an agent a
//     prompt after its PTY comes up (writing one in would race the agent's own
//     startup, and would have to go through the pane's input path to stay on
//     the right side of internal/pane's paste gate). So the text is the
//     session's NAME — the thing the Inbox and the pane view's status bar
//     already display, and the thing a user scanning a fleet needs. It is never
//     executed: a user who types a sentence gets a named session running the
//     default agent, never a shell trying to run their sentence. The prompt line
//     in the footer says "name" in this mode and "prompt" in the other, because
//     a box that silently changes meaning is the bug this whole lane is about.
//
//  2. WHAT THE PANE RUNS. cmd/hv has the same default and cannot be the source
//     of it: a main package cannot be imported. Duplicating the value in the
//     one other place that needs it is cheaper than a third package that exists
//     only to hold a one-element slice, and defaultPaneCommand is named after
//     cmd/hv's defaultAgentCommand so a grep finds both.
//
//  3. WHERE IT RUNS. os.Getwd() is the Console's own directory, and a long-lived
//     Console is usually sitting somewhere unrelated to the agent the user wants
//     to start — ~, or whichever repo the terminal happened to open in. The row
//     under the hand is a much better guess at "here": the user is looking at a
//     session and asking for another one like it. So the focused row's cwd wins,
//     and the Console's own is the fallback when there is no row or the row does
//     not know its directory.
//
// defaultPaneCommand is what an hv-owned pane started from the Console runs.
// hv's first-class citizen is a coding agent, so the default is the agent rather
// than a shell: `n` has to be the whole happy path, as `hv new` with no
// arguments is.
var defaultPaneCommand = []string{"claude"}

// newSessionTimeout bounds Manager.Create. Generous for the same reason
// cmd/hv's daemonStartTimeout is: the first PTY of a session pays for process
// spawn, and on Windows for ConPTY plus an AV scan of a fresh binary. A false
// failure here sends the user hunting a problem that does not exist.
const newSessionTimeout = 15 * time.Second

// newSessionMsg reports a finished Manager.Create.
//
// It is NOT paneSessionMsg, which Update answers by writing into
// paneView.status. That field is only ever drawn by the pane view, and this
// create is issued from the INBOX: routing its failure there would put the one
// sentence explaining why nothing happened on a screen the user is not looking
// at.
type newSessionMsg struct {
	ID   session.ID
	Name string
	Err  error
}

// newHVSessionCmd creates an hv-owned session with one pane in it.
//
// Panic-proof and context-bounded like every other tea.Cmd here: a Manager that
// panics must cost the user a status line, not their shell. Create and the
// first pane are one round trip because session.CreateSpec.First exists for
// exactly that — "make a session" and "start an agent in it" as one call.
func (m *model) newHVSessionCmd(name, dir string) tea.Cmd {
	return m.newHVSessionCmdWith(name, dir, defaultPaneCommand)
}

// newHVSessionCmdWith is newHVSessionCmd running a chosen agent's command
// (agentpick.go) rather than the default one.
func (m *model) newHVSessionCmdWith(name, dir string, command []string) tea.Cmd {
	if len(command) == 0 {
		command = defaultPaneCommand
	}
	if m.panes == nil || m.panes.mgr == nil {
		return nil
	}
	mgr := m.panes.mgr
	// Computed HERE, on the Update goroutine, because drawSize reads the slot
	// table the render path owns. Same rule as resizeCmd, and the same reason
	// the number is not the raw terminal size: see paneView.drawSize.
	cols, rows := m.panes.drawSize(m.width, m.height)
	spec := session.CreateSpec{
		Name: name,
		Cols: cols,
		Rows: rows,
		First: &session.PaneSpec{
			Command: append([]string(nil), command...),
			Dir:     dir,
		},
	}
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = newSessionMsg{Name: name, Err: fmt.Errorf("new session unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), newSessionTimeout)
		defer cancel()
		info, err := mgr.Create(ctx, spec)
		if err != nil {
			return newSessionMsg{Name: name, Err: err}
		}
		if info.ID == "" {
			// Nothing to open the pane view on, and opening it on "" would show
			// "no session" with no explanation. Say which half failed instead.
			return newSessionMsg{Name: name, Err: errors.New("the session manager returned no session id")}
		}
		return newSessionMsg{ID: info.ID, Name: name}
	}
}

// startFailure says why an agent could not be started in words a user can act
// on. The common case is the agent not being installed, and what reached the
// screen for it was the daemon's chain of wrappers, cut off at the width of the
// status bar before the part that said so: "new session failed: session: no
// such session: : n…".
func startFailure(err error) string {
	msg := err.Error()
	notFound := strings.Contains(msg, "executable file not found") ||
		(strings.Contains(msg, "fork/exec") && strings.Contains(msg, "no such file or directory"))
	if !notFound || len(defaultPaneCommand) == 0 {
		return msg
	}
	where := "the config file (`hv config` shows where)"
	if p, perr := config.Path(); perr == nil {
		where = p
	}
	return fmt.Sprintf("%s is not on your PATH: install it, or set \"command\" in %s",
		defaultPaneCommand[0], where)
}

// newSessionDir is where a new session starts: the focused row's directory, else
// this process's. See decision 3 in this file's header.
func (m *model) newSessionDir() string {
	if it, ok := focusedItem(m.visible(), m.focusID); ok && it.Session.CWD != "" {
		return it.Session.CWD
	}
	cwd, err := os.Getwd()
	if err != nil {
		// "." is what the old Runner path used, and a Manager resolves it
		// against the daemon's cwd rather than refusing to start.
		return "."
	}
	return cwd
}

// ownsPanes reports whether this Console can create and render hv's own panes.
// Every daemon-attached console can; the plain Inbox cannot, and must keep its
// Phase 1 behaviour untouched.
func (m *model) ownsPanes() bool { return m.panes != nil && m.panes.mgr != nil }

// promptLabel is what the new-session box calls itself.
//
// The two doors do different things with the typed text (see decision 1), and a
// one-line box that does not say which one is open is how a user types a
// sentence expecting a prompt and gets a session named after it.
func (m *model) promptLabel() string {
	if m.ownsPanes() {
		if len(m.pick.choices) > 1 {
			return "new " + m.pickedLabel() + " agent" + m.pickHint() + ", name (optional): "
		}
		return "new " + strings.Join(defaultPaneCommand, " ") + " agent, name (optional): "
	}
	return "new background agent, its first prompt: "
}

// newSessionLabel names a just-created session for the status bar: what the user
// typed if they typed anything, else the id the Manager assigned. Never blank —
// "started " on its own tells the user nothing about what started.
func (m *model) newSessionLabel(msg newSessionMsg) string {
	if msg.Name != "" {
		return msg.Name
	}
	return string(msg.ID)
}
