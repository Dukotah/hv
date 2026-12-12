package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
)

// Regression tests for what exploratory QA of the real Console found on
// Windows. Each names the symptom a user saw.

// ownedConsole is a Console attached to a fake daemon whose session list has
// been delivered, the way the first owners poll delivers it.
func ownedConsole(t *testing.T, mgr *fakeManager) *model {
	t.Helper()
	m := newModel(Options{Manager: mgr, Client: "test"})
	m.annotator = nil
	list, err := mgr.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m.Update(ownersMsg{Sessions: list})
	return m
}

func scanned(sessions ...fleet.Session) scanMsg {
	now := time.Now()
	items := rank.Inbox(sessions, now)
	return scanMsg(scanResult{Items: items, Count: rank.Counts(items), At: now})
}

// Symptom: alt+0 showed a list without the agents the user had just started in
// hv, because the list only had what the process scan recognised.
func TestEveryAgentHvRunsIsInTheList(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)

	items := m.visible()
	if len(items) != 1 || items[0].Session.ID != "s1" {
		t.Fatalf("the hv session is not in the list: %+v", items)
	}
	if _, ok := m.ownedSession(items[0].Session); !ok {
		t.Fatal("the stand-in row does not map back to its session, so enter could not open it")
	}

	// Once the scan sees the agent's process, its row replaces the stand-in:
	// one agent, one row.
	m.Update(scanned(fleet.Session{ID: "pid:1000", PID: 1000, State: fleet.StateNeedsInput}))
	items = m.visible()
	if len(items) != 1 || items[0].Session.ID != "pid:1000" {
		t.Fatalf("want only the scanned row, got %+v", items)
	}

	m.Update(keyPress("enter"))
	if m.mode != modePanes || m.panes.sid != "s1" {
		t.Fatalf("enter did not open the agent: mode %v sid %q", m.mode, m.panes.sid)
	}
}

// Symptom: an agent that crashed vanished from the list while its session
// lived on in the daemon, with nothing on screen to find or close it by.
func TestAnExitedAgentStaysInTheListAndSaysSo(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	mgr.panes[0].Exited, mgr.panes[0].ExitCode = true, 3
	m := ownedConsole(t, mgr)

	items := m.visible()
	if len(items) != 1 || !strings.Contains(items[0].Why, "exited") || !strings.Contains(items[0].Why, "exit 3") {
		t.Fatalf("want one row saying the agent exited with 3, got %+v", items)
	}
}

// Symptom: right after starting a second agent, alt+1 went to the wrong one and
// ctrl+pgdown did nothing, for up to one poll, because the tab strip did not
// know the new agent existed yet.
func TestANewAgentGetsItsTabAtOnce(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)

	m.Update(newSessionMsg{ID: "s2", Name: "second"})
	if !hasSession(m.sessions, "s2") {
		t.Fatalf("the new agent has no tab: %+v", m.sessions)
	}
	if len(m.buildTabs()) != 2 {
		t.Fatalf("want 2 tabs, got %d", len(m.buildTabs()))
	}
	cmd, ok := m.directKey("ctrl+pgdown")
	if !ok || cmd == nil {
		t.Fatal("ctrl+pgdown from the new agent did nothing")
	}
	if msg, _ := cmd().(paneSessionMsg); msg.ID != "s1" {
		t.Fatalf("ctrl+pgdown went to %q, want s1", msg.ID)
	}
	found := false
	for _, it := range m.visible() {
		found = found || it.Session.ID == "s2"
	}
	if !found {
		t.Fatal("the new agent is not in the list until the next poll")
	}
}

// Symptom: every split failed with "new pane: no command".
func TestASplitStartsAnAgentInTheSameFolder(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	mgr.panes[0].Dir = "/work/api"
	pv := openView(t, mgr, 80, 25)
	pv.render()

	pv.key(keyPress("ctrl+]"))
	_, cmd := pv.key(keyPress("|"))
	if cmd == nil {
		t.Fatal("split issued no Manager call")
	}
	if msg := cmd().(paneMsg); msg.Err != nil {
		t.Fatal(msg.Err)
	}
	if len(mgr.paneSpecs) != 1 {
		t.Fatalf("want one NewPane, got %d", len(mgr.paneSpecs))
	}
	spec := mgr.paneSpecs[0]
	if len(spec.Command) == 0 {
		t.Fatal("the split carries no command, which the daemon refuses")
	}
	if spec.Dir != "/work/api" {
		t.Fatalf("the split starts in %q, want the focused agent's folder", spec.Dir)
	}
}

// Symptom: closing an agent's only pane left "session has no panes" on screen,
// a second close answered with a raw protocol error, and the empty session
// stayed in `hv ls`.
func TestClosingTheLastPaneEndsTheAgentAndGoesToTheList(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)
	m.enterPanes("s1")
	m.render()

	m.Update(keyPress("ctrl+]"))
	_, cmd := m.Update(keyPress("x"))
	if cmd == nil {
		t.Fatal("close issued no Manager call")
	}
	msg, ok := cmd().(paneMsg)
	if !ok || msg.Err != nil || msg.Ended != "s1" {
		t.Fatalf("want the session ended, got %+v", msg)
	}
	if len(mgr.closed) != 1 || len(mgr.killed) != 1 || mgr.killed[0] != "s1" {
		t.Fatalf("closed %v killed %v", mgr.closed, mgr.killed)
	}
	m.Update(msg)
	if m.mode != modeList {
		t.Fatalf("still in mode %v after the agent ended", m.mode)
	}
	if hasSession(m.sessions, "s1") || len(m.visible()) != 0 {
		t.Fatal("the ended agent is still listed")
	}
}

func TestClosingOneOfTwoPanesKeepsTheAgent(t *testing.T) {
	mgr := newFakeManager(t, 2, 80, 25)
	pv := openView(t, mgr, 80, 25)
	pv.render()
	pv.key(keyPress("ctrl+]"))
	_, cmd := pv.key(keyPress("x"))
	if msg := cmd().(paneMsg); msg.Ended != "" || len(mgr.killed) != 0 {
		t.Fatalf("closing one of two panes ended the session: %+v killed %v", msg, mgr.killed)
	}
	if cmd := pv.closeCmd("s1", ""); cmd != nil {
		t.Fatal("a close with no pane to close went to the Manager")
	}
}

// Symptom: typing into an agent that had exited sent every key into a closed
// backend; on Windows each one printed a log line across the Console.
func TestKeysForAnExitedAgentAreNotSent(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	mgr.panes[0].Exited = true
	pv := openView(t, mgr, 100, 25)
	pv.render()

	pv.key(keyPress("a"))
	if n := len(mgr.fake("a").Keys); n != 0 {
		t.Fatalf("%d key(s) were sent to an exited agent", n)
	}
	if status := ansi.Strip(pv.renderStatus()); !strings.Contains(status, "ctrl+] x closes it") {
		t.Fatalf("the status line does not say what to do: %q", status)
	}
	// The prefix still works, or the user would be stuck.
	pv.key(keyPress("ctrl+]"))
	if pv.mode() != input.ModeCommand {
		t.Fatalf("the prefix did not reach hv: mode %v", pv.mode())
	}
}

// Symptom: with a dozen agents on an 80-column window the strip always started
// at tab 1, so the tab of the agent on screen was cut off.
func TestTheTabStripAlwaysShowsTheCurrentAgent(t *testing.T) {
	for _, w := range []int{40, 60, 80, 100, 160} {
		for cur := 1; cur <= 12; cur++ {
			pv := newPaneView(nil, "test")
			pv.setSize(w, 24)
			for i := 1; i <= 12; i++ {
				pv.tabs = append(pv.tabs, paneTab{sid: session.ID(fmt.Sprintf("s%d", i)), name: fmt.Sprintf("proj%02d", i)})
			}
			pv.sid = session.ID(fmt.Sprintf("s%d", cur))
			out := ansi.Strip(pv.renderTabs())
			if got := displayWidth(out); got > w {
				t.Fatalf("w=%d cur=%d: strip is %d cells: %q", w, cur, got, out)
			}
			want := fmt.Sprintf(" %d proj%02d ", cur, cur)
			if !strings.Contains(out, want) {
				t.Fatalf("w=%d: the current tab %q is not on the strip: %q", w, want, out)
			}
			hit := false
			for _, h := range pv.hits {
				hit = hit || (h.kind == tabSession && h.sid == pv.sid)
			}
			if !hit {
				t.Fatalf("w=%d cur=%d: the current tab is drawn but not clickable", w, cur)
			}
		}
	}
}

// Symptom: the footer hint was capped at half the row and ended "? al…" at 120
// columns, so the one key that explains the others was never readable.
func TestTheFooterAlwaysShowsTheHelpKey(t *testing.T) {
	for w := 60; w <= 220; w++ {
		m := newModel(Options{})
		m.annotator = nil
		m.counts = map[rank.Bucket]int{rank.BucketDone: 2, rank.BucketWorking: 1, rank.BucketUnknown: 1}
		got := ansi.Strip(m.renderFooter(w))
		if !strings.Contains(got, "? all keys") {
			t.Fatalf("w=%d: the footer lost the help key: %q", w, got)
		}
		if strings.HasSuffix(strings.TrimSpace(got), "…") {
			t.Fatalf("w=%d: the hint is cut mid-entry: %q", w, got)
		}
	}
}

// Symptom: after the first action ("started api") the footer showed that
// message for the rest of the session and never a key hint again.
func TestAStatusMessageLastsOneKeystroke(t *testing.T) {
	m := newModel(Options{})
	m.annotator = nil
	m.status = "started api"
	m.Update(keyPress("j"))
	if m.status != "" {
		t.Fatalf("the status outlived the next key: %q", m.status)
	}
}

func TestWOpensTheAgentWaitingOnYou(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)
	m.Update(scanned(
		fleet.Session{ID: "pid:1000", PID: 1000, State: fleet.StateNeedsInput},
		fleet.Session{ID: "other", Name: "elsewhere", State: fleet.StateIdle},
	))
	m.focusID = "other"
	m.Update(keyPress("w"))
	if m.mode != modePanes || m.panes.sid != "s1" {
		t.Fatalf("w did not open the waiting agent: mode %v sid %q", m.mode, m.panes.sid)
	}

	calm := newModel(Options{})
	calm.annotator = nil
	calm.Update(scanned(fleet.Session{ID: "x", State: fleet.StateIdle}))
	calm.Update(keyPress("w"))
	if calm.mode != modeList || !strings.Contains(calm.status, "nothing is waiting") {
		t.Fatalf("w with nothing waiting: mode %v status %q", calm.mode, calm.status)
	}
}

// From inside any agent, alt+w goes to the one that is waiting, and the tab row
// says that one is.
func TestAltWGoesToTheWaitingAgentFromInsideAnother(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)
	t0 := time.Now()
	m.setSessions([]session.Info{{ID: "s1", Name: "api", Created: t0}, {ID: "s2", Name: "web", Created: t0.Add(time.Second)}})
	m.owned = map[string]session.ID{"s1": "s1", "s2": "s2"}
	m.items = []rank.Item{{Session: fleet.Session{ID: "s2"}, Bucket: rank.BucketBlocked, Why: "waiting"}}
	m.enterPanes("s1")

	m.panes.tabs = m.buildTabs()
	m.panes.setSize(100, 24)
	if out := ansi.Strip(m.panes.renderTabs()); !strings.Contains(out, "1 waiting · alt+w") {
		t.Fatalf("the tab row does not say an agent is waiting: %q", out)
	}
	cmd, ok := m.directKey("alt+w")
	if !ok || cmd == nil {
		t.Fatal("alt+w did nothing")
	}
	if msg, _ := cmd().(paneSessionMsg); msg.ID != "s2" {
		t.Fatalf("alt+w went to %q, want s2", msg.ID)
	}

	m.panes.sid = "s2"
	if cmd, _ := m.directKey("alt+w"); cmd != nil || !strings.Contains(m.panes.status, "nothing else") {
		t.Fatalf("alt+w on the only waiting agent: status %q", m.panes.status)
	}
}

// Symptom: alt+2 from the agent list did nothing; it only worked from inside
// another agent.
func TestAltNumberOpensThatAgentFromTheList(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)
	m.Update(keyPress("alt+1"))
	if m.mode != modePanes || m.panes.sid != "s1" {
		t.Fatalf("alt+1 from the list: mode %v sid %q", m.mode, m.panes.sid)
	}
	m.leavePanes()
	m.Update(keyPress("alt+5"))
	if m.mode != modeList || !strings.Contains(m.status, "no agent 5") {
		t.Fatalf("alt+5 with one agent: mode %v status %q", m.mode, m.status)
	}
	// alt+g is the grid from the list as well as from an agent.
	m.Update(keyPress("alt+g"))
	if m.mode != modePanes || !m.panes.grid {
		t.Fatalf("alt+g from the list did not open the grid: mode %v", m.mode)
	}
}

func TestAMissingAgentIsExplainedNotDumped(t *testing.T) {
	err := errors.New(`not_found: session: new pane: pane: start claude: exec: "claude": executable file not found in %PATH%`)
	if got := startFailure(err); !strings.Contains(got, "not on your PATH") || !strings.Contains(got, "command") {
		t.Fatalf("got %q", got)
	}
	other := errors.New("daemon went away")
	if got := startFailure(other); got != other.Error() {
		t.Fatalf("an unrelated error was rewritten: %q", got)
	}
}

// Symptom (playtest with real Claude Code): the row for an agent hv runs was
// titled with Claude's own conversation title — "pt-alpha-c2", later
// "rename-greet-user-to-greet" — while its tab, `hv ls` and `hv attach` all
// called it pt-alpha; cut to six characters it was "rename…". The row, the
// detail pane and the Console's notifications use the hv session's name.
func TestAnAgentHvRunsIsCalledByItsSessionName(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)
	m.Update(scanned(fleet.Session{ID: "pid:1000", PID: 1000, Name: "rename-greet-user-to-greet", Harness: "claude-code", State: fleet.StateIdle}))

	items := m.visible()
	if len(items) != 1 {
		t.Fatalf("items = %+v", items)
	}
	if got := m.label(items[0].Session); got != "demo" {
		t.Fatalf("label = %q, want the hv session name %q", got, "demo")
	}
	row := ansi.Strip(m.renderRow(items[0], 58, false, 1))
	if !strings.Contains(row, "demo") || strings.Contains(row, "rename") {
		t.Fatalf("row = %q, want it titled by the session name", row)
	}
	if obs := m.notifyObservations(); len(obs) != 1 || obs[0].Name != "demo" {
		t.Fatalf("notification name = %+v, want demo", obs)
	}
	// A row hv does not run keeps the name its source found.
	if got := m.label(fleet.Session{ID: "pid:7", PID: 7, Name: "other-term"}); got != "other-term" {
		t.Fatalf("label of a foreign row = %q", got)
	}
}

// Symptom (playtest): two agents waiting, the cursor on the top one (the
// longest wait, where it sits after alt+0 from it); w opened the OTHER one,
// and the "1" typed next approved a plan nobody had read yet.
func TestWOpensTheLongestWaitNotTheOneAfterTheCursor(t *testing.T) {
	items := []rank.Item{
		{Session: fleet.Session{ID: "a"}, Bucket: rank.BucketBlocked},
		{Session: fleet.Session{ID: "b"}, Bucket: rank.BucketBlocked},
		{Session: fleet.Session{ID: "c"}, Bucket: rank.BucketDone},
	}
	if id, ok := firstWaitingRow(items); !ok || id != "a" {
		t.Fatalf("w opens %q, want a (the longest wait)", id)
	}
	if _, ok := firstWaitingRow(items[2:]); ok {
		t.Fatal("w found a waiting agent where none waits")
	}
}

func TestConsoleHelpShowsLostAgentActions(t *testing.T) {
	m := newModel(Options{})
	out := ansi.Strip(m.renderHelp(140, 60))
	for _, want := range []string{"restore agents from last time", "forget agents from last time"} {
		if !strings.Contains(out, want) {
			t.Errorf("Console help omits %q: %q", want, out)
		}
	}
}

func TestExitedAgentTabsDistinguishSuccessFromFailure(t *testing.T) {
	for _, tt := range []struct {
		name string
		code int
		err  string
		mark string
	}{
		{"clean", 0, "", "✓"},
		{"failed", 3, "exit status 3", "✗"},
		{"killed", -1, "signal: killed", "✗"},
		{"unknown", -1, "", "?"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mgr := newFakeManager(t, 1, 80, 25)
			mgr.panes[0].Exited, mgr.panes[0].ExitCode, mgr.panes[0].ExitErr = true, tt.code, tt.err
			m := ownedConsole(t, mgr)
			pv := newPaneView(nil, "test")
			pv.setSize(100, 24)
			pv.tabs = m.buildTabs()
			if len(pv.tabs) != 1 {
				t.Fatalf("expected one tab, got %+v", pv.tabs)
			}
			out := ansi.Strip(pv.renderTabs())
			label := truncate(pv.tabs[0].name, tabNameMax)
			if want := " 1 " + label + " " + tt.mark + " "; !strings.Contains(out, want) {
				t.Errorf("tab strip %q doesn't contain %q", out, want)
			}
		})
	}
}
