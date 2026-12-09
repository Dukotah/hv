package ui

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
)

// replaceFake is fakeManager with NewPane and ClosePane that really change the
// session, so a restart can be followed through to the pane that replaced the
// dead one.
type replaceFake struct {
	*fakeManager
	newErr error
}

func (f *replaceFake) NewPane(_ context.Context, _ session.ID, spec session.PaneSpec) (session.PaneInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paneSpecs = append(f.paneSpecs, spec)
	if f.newErr != nil {
		return session.PaneInfo{}, f.newErr
	}
	id := session.PaneID(fmt.Sprintf("n%d", len(f.paneSpecs)))
	if err := f.tree.Split(spec.Target, spec.Split, id); err != nil {
		return session.PaneInfo{}, err
	}
	fk := pane.NewFake(20, 5)
	f.backends[id] = fk
	pi := session.PaneInfo{ID: id, Cols: 20, Rows: 5, Command: spec.Command, Dir: spec.Dir, Pid: 4000 + len(f.paneSpecs)}
	f.panes = append(f.panes, pi)
	return pi, nil
}

func (f *replaceFake) ClosePane(_ context.Context, _ session.ID, p session.PaneID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, p)
	if err := f.tree.Remove(p); err != nil {
		return err
	}
	out := f.panes[:0]
	for _, x := range f.panes {
		if x.ID != p {
			out = append(out, x)
		}
	}
	f.panes = out
	return nil
}

func deadAgent(t *testing.T, command ...string) *replaceFake {
	t.Helper()
	f := &replaceFake{fakeManager: newFakeManager(t, 1, 100, 25)}
	f.panes[0].Exited, f.panes[0].ExitCode = true, 0
	f.panes[0].Command = command
	f.panes[0].Dir = "/work/api"
	return f
}

func shortGrace(t *testing.T) {
	t.Helper()
	old := roster.FallbackGrace
	roster.FallbackGrace = 30 * time.Millisecond
	t.Cleanup(func() { roster.FallbackGrace = old })
}

// Symptom: an agent that exited left a dead pane whose only key was "close";
// starting it again meant remembering its folder and agent and doing it by
// hand. r on its row starts the same agent in the same folder, continuing its
// conversation where the agent can, in the dead pane's place.
func TestROnAnExitedAgentsRowRestartsItInPlace(t *testing.T) {
	shortGrace(t)
	f := deadAgent(t, "gemini")
	m := ownedConsole(t, f.fakeManager)
	m.panes = newPaneView(f, "test")
	m.width, m.height = 100, 25

	items := m.visible()
	if len(items) != 1 || !strings.Contains(items[0].Why, "r restarts") {
		t.Fatalf("the exited row does not say how to restart it: %+v", items)
	}
	// Seen at 80 columns in the real ConPTY: the row ended "r restar…".
	m.width, m.height = 80, 24
	if row := ansi.Strip(m.render()); !strings.Contains(row, "r restarts") {
		t.Fatalf("at 80 columns the r key is cut off the row:\n%s", row)
	}
	m.width, m.height = 100, 25
	m.focusID = items[0].Session.ID

	_, cmd := m.Update(keyPress("r"))
	if cmd == nil {
		t.Fatalf("r on an exited agent did nothing; status %q", m.status)
	}
	msg, ok := cmd().(restartMsg)
	if !ok || msg.err != nil {
		t.Fatalf("restart failed: %+v", msg)
	}
	if len(f.paneSpecs) != 1 {
		t.Fatalf("want one new pane, got %d", len(f.paneSpecs))
	}
	spec := f.paneSpecs[0]
	if want := []string{"gemini", "--resume", "latest"}; !reflect.DeepEqual(spec.Command, want) {
		t.Fatalf("restarted with %v, want the agent's continue form %v", spec.Command, want)
	}
	if spec.Dir != "/work/api" || spec.Target != "a" {
		t.Fatalf("new pane dir %q target %q, want the dead pane's folder and place", spec.Dir, spec.Target)
	}
	if len(f.closed) != 1 || f.closed[0] != "a" {
		t.Fatalf("the dead pane was not replaced: closed %v", f.closed)
	}
	if msg.sid != "s1" || len(f.killed) != 0 {
		t.Fatalf("the restart left its session: sid %q killed %v", msg.sid, f.killed)
	}

	m.Update(msg)
	if m.mode != modePanes || m.panes.sid != "s1" {
		t.Fatalf("after a restart from the list the agent is not open: mode %v sid %q", m.mode, m.panes.sid)
	}
	if !strings.Contains(m.panes.status, "restarted demo") {
		t.Fatalf("status %q", m.panes.status)
	}
	// The resize that follows opening it must not wipe the confirmation
	// (seen in the real ConPTY: the status line went blank).
	m.Update(paneMsg{Verb: "resize"})
	if !strings.Contains(m.panes.status, "restarted demo") {
		t.Fatalf("a successful resize cleared the status: %q", m.panes.status)
	}
}

// Inside the dead agent: plain r (or enter) and ctrl+] r both restart it, and
// the status row names the key.
func TestRInsideAnExitedAgentRestartsIt(t *testing.T) {
	shortGrace(t)
	for _, keys := range [][]string{{"r"}, {"enter"}, {"ctrl+]", "r"}} {
		f := deadAgent(t, "pwsh", "-NoLogo")
		m := ownedConsole(t, f.fakeManager)
		m.panes = newPaneView(f, "test")
		m.width, m.height = 100, 25
		m.enterPanes("s1")
		m.render()
		if s := ansi.Strip(m.panes.renderStatus()); !strings.Contains(s, "r restarts it") {
			t.Fatalf("the status row does not name the restart key: %q", s)
		}
		var last func() any
		for _, k := range keys {
			_, c := m.Update(keyPress(k))
			if c != nil {
				last = func() any { return c() }
			}
		}
		if last == nil {
			t.Fatalf("%v in a dead pane did nothing", keys)
		}
		msg, ok := last().(restartMsg)
		if !ok || msg.err != nil {
			t.Fatalf("%v: restart failed: %+v", keys, msg)
		}
		if got := f.paneSpecs[0].Command; !reflect.DeepEqual(got, []string{"pwsh", "-NoLogo"}) {
			t.Fatalf("%v: restarted %v, want the same command", keys, got)
		}
		m.Update(msg)
		if m.mode != modePanes || len(m.panes.info.Panes) != 1 || m.panes.info.Panes[0].Exited {
			t.Fatalf("%v: the view does not show the new agent: %+v", keys, m.panes.info.Panes)
		}
	}
}

// A running agent is not restarted out from under the user.
func TestRDoesNotRestartARunningAgent(t *testing.T) {
	f := &replaceFake{fakeManager: newFakeManager(t, 1, 100, 25)}
	m := ownedConsole(t, f.fakeManager)
	m.panes = newPaneView(f, "test")
	m.focusID = m.visible()[0].Session.ID
	_, cmd := m.Update(keyPress("r"))
	if cmd != nil || len(f.paneSpecs) != 0 {
		t.Fatal("r restarted a running agent")
	}
	if !strings.Contains(m.status, "still running") {
		t.Fatalf("status %q", m.status)
	}

	m.enterPanes("s1")
	m.render()
	m.Update(keyPress("ctrl+]"))
	m.Update(keyPress("r"))
	if len(f.paneSpecs) != 0 || !strings.Contains(m.panes.status, "still running") {
		t.Fatalf("ctrl+] r on a running agent: specs %d status %q", len(f.paneSpecs), m.panes.status)
	}
}

// A dead pane that cannot be split is replaced by a fresh session of the same
// name rather than left dead.
func TestARestartThatCannotSplitStartsAFreshSession(t *testing.T) {
	shortGrace(t)
	f := deadAgent(t, "pwsh")
	f.newErr = errors.New("pane too small to split")
	in, _ := f.Get(context.Background(), "s1")
	cmd, sid, err := restartAgent(context.Background(), f, in, in.Panes[0], 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.killed) != 1 || f.killed[0] != "s1" || sid == "" {
		t.Fatalf("killed %v sid %q", f.killed, sid)
	}
	if !reflect.DeepEqual(cmd, []string{"pwsh"}) {
		t.Fatalf("cmd %v", cmd)
	}
}
