package ui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/session"
)

// Words a new user would have to look up. None of them may reach the screen.
var jargon = []string{"PASSTHROUGH", "passthrough", "Inbox", "daemon", "harness", "Phase", "manager:", "backend", "in-process"}

func noJargon(t *testing.T, where, frame string) {
	t.Helper()
	for _, j := range jargon {
		if strings.Contains(frame, j) {
			t.Errorf("%s says %q:\n%s", where, j, frame)
		}
	}
}

// Symptom: the status line said PASSTHROUGH, which means nothing to someone
// who has not read hv's source. It says whose keys these are instead.
func TestTheStatusLineSaysWhereTheKeysGoInWords(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	m.name = "api"
	pv := openView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	last := out[strings.LastIndex(out, "\n")+1:]
	if !strings.Contains(last, "typing into api") || !strings.Contains(last, "ctrl+] ? keys") {
		t.Fatalf("status line: %q", last)
	}
	noJargon(t, "the pane status line", last)
	pv.key(keyPress("ctrl+]"))
	out = ansi.Strip(pv.render())
	if last = out[strings.LastIndex(out, "\n")+1:]; !strings.Contains(last, "press a key") {
		t.Fatalf("command mode status line: %q", last)
	}
}

// Every screen a user can reach from the list, at the size people open `?` in.
func TestNoScreenUsesHvsInternalWords(t *testing.T) {
	mgr := newFakeManager(t, 2, 80, 24)
	mgr.panes[1].Exited = true
	m := ownedConsole(t, mgr)
	m.width, m.height = 80, 24
	m.cfg.NoBanner = true
	noJargon(t, "the agent list", ansi.Strip(m.render()))
	m.Update(keyPress("?"))
	noJargon(t, "the list's help", ansi.Strip(m.render()))
	m.Update(keyPress("esc"))
	m.Update(keyPress(","))
	noJargon(t, "settings", ansi.Strip(m.render()))
	m.Update(keyPress("esc"))
	m.Update(keyPress("n"))
	noJargon(t, "the new-agent box", ansi.Strip(m.render()))
	m.Update(keyPress("esc"))

	m.enterPanes("s1")
	m.panes.setSize(80, 24)
	noJargon(t, "an agent", ansi.Strip(m.render()))
	m.Update(keyPress("ctrl+]"))
	m.Update(keyPress("?"))
	noJargon(t, "the agent's help", ansi.Strip(m.render()))

	pv := newPaneView(mgr, "t")
	pv.setSize(80, 24)
	for _, l := range pv.emptyLines() {
		noJargon(t, "the no-agent screen", l)
	}
	pv.open("gone")
	pv.err = context.DeadlineExceeded
	for _, l := range pv.emptyLines() {
		noJargon(t, "the unreachable-agent screen", l)
	}
	noJargon(t, "a pane that cannot be drawn", "this pane cannot be drawn here")
}

// Symptom: at 80x24 both help screens were cut off at the bottom, and the keys
// that need no prefix (alt+number, the fastest way between agents) were on
// neither.
func TestBothHelpScreensFitAt80x24AndListTheDirectKeys(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 24)
	pv := openView(t, mgr, 80, 24)
	pv.help = true
	frame := ansi.Strip(pv.render())
	rows := strings.Split(frame, "\n")
	if len(rows) != 24 {
		t.Fatalf("help is %d rows", len(rows))
	}
	for _, r := range rows {
		if displayWidth(r) > 80 {
			t.Fatalf("help row wider than the screen: %q", r)
		}
	}
	for _, b := range pv.keymap.HelpRows(input.ModeCommand) {
		if !strings.Contains(frame, b.Desc[:min(len(b.Desc), 18)]) {
			t.Errorf("the pane help lost %q (%s)", b.Desc, b.Keys)
		}
	}
	for _, d := range directKeys {
		if !strings.Contains(frame, d.keys) {
			t.Errorf("the pane help does not list %q", d.keys)
		}
	}
	if !strings.Contains(frame, "press any key to go back") {
		t.Fatalf("the help's last line is cut off:\n%s", frame)
	}

	m := newModel(Options{})
	m.annotator = nil
	m.width, m.height = 80, 24
	m.cfg.NoBanner = true
	m.mode = modeHelp
	frame = ansi.Strip(m.render())
	for _, r := range helpRows() {
		if !strings.Contains(frame, r.Desc[:min(len(r.Desc), 18)]) {
			t.Errorf("the list help lost %q (%s)", r.Desc, r.Keys)
		}
	}
	if !strings.Contains(frame, "alt+1-9") || !strings.Contains(frame, "? or esc closes this") {
		t.Fatalf("list help:\n%s", frame)
	}
}

// Every no-prefix key the help lists is a key hv really takes.
func TestTheDirectKeysInHelpAreReal(t *testing.T) {
	for _, d := range directKeys {
		if d.probe == "" {
			continue
		}
		mgr := newFakeManager(t, 1, 80, 25)
		m := ownedConsole(t, mgr)
		m.setSessions([]session.Info{{ID: "s1", Name: "demo"}})
		m.enterPanes("s1")
		if _, ok := m.directKey(d.probe); !ok {
			t.Errorf("help lists %s (%q) but an agent does not take it", d.keys, d.probe)
		}
		if d.inList {
			m.leavePanes()
			if _, ok := m.consoleTabKey(d.probe); !ok {
				t.Errorf("help lists %s for the agent list but the list does not take it", d.keys)
			}
		}
	}
}

// Symptom: ctrl+] ctrl+arrow was in the help as "resize", but nothing handled
// it: the key reached nothing and said nothing. The keys work now (#13); when
// they cannot, because the daemon sends no layout, they still say why.
func TestTheResizeKeysSayWhyTheyCannot(t *testing.T) {
	mgr := newFakeManager(t, 2, 100, 25)
	pv := openView(t, mgr, 100, 25)
	pv.render()
	pv.key(keyPress("ctrl+]"))
	pv.key(keyPress("ctrl+left"))
	if !strings.Contains(pv.status, "restart it on this version") {
		t.Fatalf("resize key status %q", pv.status)
	}
}
