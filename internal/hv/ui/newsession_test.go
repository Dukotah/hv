package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/hv/actions"
	"github.com/Dukotah/hv/internal/hv/rank"
	"github.com/Dukotah/hv/internal/hv/session"
)

// This file protects the Console's own new-session door: `n` has to open the
// SAME kind of session `hv new` does whenever this Console can own one, and has
// to keep opening the Phase 1 observer-only one when it cannot.
//
// creatingManager records what Create was asked for. It overrides fakeManager's
// Create rather than editing it, so the rest of the suite is untouched.
type creatingManager struct {
	*fakeManager

	mu    sync.Mutex
	specs []session.CreateSpec
	newID session.ID
	err   error
	boom  bool
	noID  bool
}

func newCreatingManager(t *testing.T) *creatingManager {
	t.Helper()
	return &creatingManager{fakeManager: newFakeManager(t, 2, 80, 25), newID: "s-new"}
}

func (c *creatingManager) Create(_ context.Context, spec session.CreateSpec) (session.Info, error) {
	c.mu.Lock()
	c.specs = append(c.specs, spec)
	boom, err, noID, id := c.boom, c.err, c.noID, c.newID
	c.mu.Unlock()
	if boom {
		panic("creating manager: Create")
	}
	if err != nil {
		return session.Info{}, err
	}
	if noID {
		return session.Info{Name: spec.Name}, nil
	}
	return session.Info{ID: id, Name: spec.Name}, nil
}

func (c *creatingManager) spec(t *testing.T) session.CreateSpec {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.specs) != 1 {
		t.Fatalf("Create was called %d times, want exactly 1", len(c.specs))
	}
	return c.specs[0]
}

// noGeomCreating is creatingManager with no geometry to offer: session.Mux as it
// is today. Geometry is shadowed with a different signature so the type
// ASSERTION fails, which is the only way to model a Manager that implements
// neither optional interface (see plainManager in panes_verify_test.go).
type noGeomCreating struct{ *creatingManager }

func (noGeomCreating) Geometry() {}

// typeNewSession presses `n`, types text, and presses enter, returning whatever
// tea.Cmd the accept produced. It goes through Update and mapKey rather than
// setting m.mode, because the binding is half of what is under test.
func typeNewSession(t *testing.T, m *model, text string) tea.Cmd {
	t.Helper()
	if _, cmd := m.Update(keyPress("n")); cmd != nil {
		t.Fatal("opening the new-session prompt must not touch anything yet")
	}
	if m.mode != modePrompt {
		t.Fatalf("`n` left the console in mode %v, want the new-session prompt", m.mode)
	}
	if text != "" {
		m.Update(tea.PasteMsg{Content: text})
		if m.prompt != text {
			t.Fatalf("typed text landed as %q", m.prompt)
		}
	}
	_, cmd := m.Update(keyPress("enter"))
	return cmd
}

// TestNewSessionKeyCreatesAnHVOwnedPaneWhenTheConsoleHasAManager is the whole
// point of this lane.
//
// A Console attached to a daemon owns panes. Before this, `n` there shelled out
// through actions.Runner and produced a session hv could only watch — no pane,
// no keyboard, nothing the pane view could render — while `hv new` on the
// command line produced a real one. Two doors to one thing, and the user had no
// way to know which they had used.
func TestNewSessionKeyCreatesAnHVOwnedPaneWhenTheConsoleHasAManager(t *testing.T) {
	mgr := newCreatingManager(t)
	r := &recRunner{}
	m := newModel(Options{Manager: mgr, Client: "test", Runner: r})

	cmd := typeNewSession(t, m, "nightly sweep")
	if cmd == nil {
		t.Fatal("accepting the prompt did nothing at all")
	}
	msg, ok := cmd().(newSessionMsg)
	if !ok {
		t.Fatalf("want a newSessionMsg, got %T", msg)
	}
	if msg.Err != nil {
		t.Fatalf("create failed: %v", msg.Err)
	}
	if len(r.calls) != 0 {
		t.Fatalf("the Runner was used anyway (%v): the session hv owns is not the one it shells out for", r.calls)
	}

	spec := mgr.spec(t)
	if spec.First == nil {
		t.Fatal("the session was created with no pane, so there is nothing to attach to")
	}
	if got := strings.Join(spec.First.Command, " "); got != strings.Join(defaultPaneCommand, " ") {
		t.Fatalf("the pane runs %q, want the default agent %q", got, defaultPaneCommand)
	}
	// The typed text is the NAME (newsession.go decision 1). A user typing a
	// sentence and getting a shell trying to run it is the bug that decision
	// exists to foreclose, so the sentence must not reach Command.
	if spec.Name != "nightly sweep" {
		t.Fatalf("typed text became %q, want the session name", spec.Name)
	}
	for _, arg := range spec.First.Command {
		if strings.Contains(arg, "nightly") {
			t.Fatalf("the typed text was handed to the pane as a command: %q", spec.First.Command)
		}
	}
	if spec.First.Dir == "" {
		t.Fatal("the pane was given no directory, so it starts wherever the daemon happens to live")
	}
	if spec.Cols < 1 || spec.Rows < 1 {
		t.Fatalf("the session was created at %dx%d", spec.Cols, spec.Rows)
	}

	// And the Console drops into the pane view on it, exactly as Options.Session
	// does at startup: a create that leaves the user in the Inbox is a session
	// they then have to go and find.
	m.Update(msg)
	if m.mode != modePanes {
		t.Fatalf("after creating a session the console is in mode %v, want the pane view", m.mode)
	}
	if m.panes.sid != msg.ID {
		t.Fatalf("the pane view opened on %q, want %q", m.panes.sid, msg.ID)
	}
	if !strings.Contains(m.status, "nightly sweep") {
		t.Fatalf("the status bar does not name what started: %q", m.status)
	}
}

// TestNewSessionKeyStillShellsOutWithNoManager guards the observer-only mode.
//
// `hv` with no daemon has no Manager and cannot own a pane. Routing `n` through
// a nil Manager there would be a dead key; routing it anywhere but the Runner
// would be a regression of the Phase 1 Inbox, which is a shipped product.
func TestNewSessionKeyStillShellsOutWithNoManager(t *testing.T) {
	r := &recRunner{}
	m := newModel(Options{Runner: r})
	var _ actions.Runner = r

	cmd := typeNewSession(t, m, "fix the flake")
	if cmd == nil {
		t.Fatal("the observer-only Inbox stopped starting sessions")
	}
	msg, ok := cmd().(actionMsg)
	if !ok {
		t.Fatalf("want an actionMsg from the Runner path, got %T", msg)
	}
	if msg.Verb != "new" || msg.Err != nil {
		t.Fatalf("got %+v", msg)
	}
	if len(r.calls) != 1 || r.calls[0] != "new" {
		t.Fatalf("runner calls = %v", r.calls)
	}
}

// TestANewSessionFailureStaysInTheInboxAndSaysSo: Manager.Create fails for
// ordinary reasons — the daemon went away, the command does not exist. The
// Console has to remain a console, and the reason has to be on the screen the
// user is actually looking at (the Inbox's status bar, not the pane view's,
// which is why this path does not reuse paneSessionMsg).
func TestANewSessionFailureStaysInTheInboxAndSaysSo(t *testing.T) {
	mgr := newCreatingManager(t)
	mgr.err = errors.New("exec: \"claude\": executable file not found in $PATH")
	m := newModel(Options{Manager: mgr, Client: "test"})

	msg := typeNewSession(t, m, "whatever")().(newSessionMsg)
	if msg.Err == nil {
		t.Fatal("a failed create reported success")
	}
	m.Update(msg)
	if m.mode != modeList {
		t.Fatalf("a failed create left the console in mode %v", m.mode)
	}
	if m.panes.sid != "" {
		t.Fatalf("a failed create opened the pane view on %q", m.panes.sid)
	}
	// In words the user can act on: which program, and that it is not on PATH.
	if !strings.Contains(m.status, "claude is not on your PATH") {
		t.Fatalf("the status bar does not say why nothing started: %q", m.status)
	}
	// Still usable: the next keystroke navigates, it does not fall over.
	if _, _ = m.Update(keyPress("j")); m.mode != modeList {
		t.Fatal("the console stopped accepting keys after a failed create")
	}
}

// TestANewSessionWithNoIDIsAnErrorNotAnEmptyPaneView: a Manager that answers
// without an id has nothing to attach to, and opening the pane view on "" shows
// "no session" with no hint that a create just failed.
func TestANewSessionWithNoIDIsAnErrorNotAnEmptyPaneView(t *testing.T) {
	mgr := newCreatingManager(t)
	mgr.noID = true
	m := newModel(Options{Manager: mgr, Client: "test"})

	msg := typeNewSession(t, m, "x")().(newSessionMsg)
	if msg.Err == nil {
		t.Fatal("a session with no id was accepted")
	}
	m.Update(msg)
	if m.mode != modeList {
		t.Fatalf("mode %v after an id-less create", m.mode)
	}
}

// TestANewSessionSurvivesAPanickingManager: every tea.Cmd in this package is
// panic-proof for one reason — a panic on a Cmd goroutine takes the process
// down and the user loses their shell, not a frame.
func TestANewSessionSurvivesAPanickingManager(t *testing.T) {
	mgr := newCreatingManager(t)
	mgr.boom = true
	m := newModel(Options{Manager: mgr, Client: "test"})

	msg, ok := typeNewSession(t, m, "x")().(newSessionMsg)
	if !ok {
		t.Fatalf("want a newSessionMsg, got %T", msg)
	}
	if msg.Err == nil {
		t.Fatal("a panicking Create reported success")
	}
	m.Update(msg)
	if m.status == "" || m.mode != modeList {
		t.Fatalf("status %q, mode %v", m.status, m.mode)
	}
}

// TestANewSessionIsCreatedWithADeadline: Create reaches a daemon over a socket.
// Without a deadline a wedged daemon wedges the Cmd goroutine forever, and the
// Console never learns that nothing started.
func TestANewSessionIsCreatedWithADeadline(t *testing.T) {
	mgr := &deadlineManager{creatingManager: newCreatingManager(t)}
	m := newModel(Options{Manager: mgr, Client: "test"})
	typeNewSession(t, m, "x")()
	if !mgr.hadDeadline {
		t.Fatal("Create was called with a context carrying no deadline")
	}
}

type deadlineManager struct {
	*creatingManager
	hadDeadline bool
}

func (d *deadlineManager) Create(ctx context.Context, spec session.CreateSpec) (session.Info, error) {
	_, d.hadDeadline = ctx.Deadline()
	return d.creatingManager.Create(ctx, spec)
}

// TestANewSessionStartsInTheFocusedRowsDirectory: the Console is long-lived and
// usually sitting in a directory that has nothing to do with the agent the user
// wants to start, while the row under their hand is the thing they are looking
// at. os.Getwd() is the fallback, not the answer.
func TestANewSessionStartsInTheFocusedRowsDirectory(t *testing.T) {
	mgr := newCreatingManager(t)
	m := newModel(Options{Manager: mgr, Client: "test"})
	m.items = []rank.Item{item("a", "a", "/srv/repos/overseer", rank.BucketBlocked)}
	m.focusID = "a"

	typeNewSession(t, m, "")()
	if got := mgr.spec(t).First.Dir; got != "/srv/repos/overseer" {
		t.Fatalf("the new pane starts in %q, want the focused row's cwd", got)
	}
}

// TestANewSessionFallsBackToTheConsolesOwnDirectory: an empty fleet, or a row
// that does not know where it lives, must still start somewhere real.
func TestANewSessionFallsBackToTheConsolesOwnDirectory(t *testing.T) {
	mgr := newCreatingManager(t)
	m := newModel(Options{Manager: mgr, Client: "test"})
	typeNewSession(t, m, "")()
	if got := mgr.spec(t).First.Dir; got == "" {
		t.Fatal("with no focused row the new pane got no directory at all")
	}
}

// TestANewSessionWorksOnAManagerThatReportsNoGeometry is the warning from the
// lane brief made into a test: fakeManager implements PaneGeometry and
// session.Mux does not, so the geometry-reporting fake is the path no user has.
// The create path computes a viewport from the slot table before any frame has
// been painted, and on the no-geometry path that table is built by
// provisionalRects.
func TestANewSessionWorksOnAManagerThatReportsNoGeometry(t *testing.T) {
	inner := newCreatingManager(t)
	mgr := noGeomCreating{inner}
	if _, ok := session.Manager(mgr).(PaneGeometry); ok {
		t.Fatal("noGeomCreating satisfies PaneGeometry, so it does not model Mux")
	}
	m := newModel(Options{Manager: mgr, Client: "test"})

	msg := typeNewSession(t, m, "no geometry")().(newSessionMsg)
	if msg.Err != nil {
		t.Fatalf("create failed on the provisional path: %v", msg.Err)
	}
	spec := inner.spec(t)
	if spec.Cols < 1 || spec.Rows < 1 {
		t.Fatalf("viewport reported as %dx%d with no geometry to read", spec.Cols, spec.Rows)
	}
	if spec.Cols > m.width || spec.Rows > m.height {
		t.Fatalf("reported %dx%d for a %dx%d terminal: an agent told it has rows that are not on screen types into nowhere",
			spec.Cols, spec.Rows, m.width, m.height)
	}
	m.Update(msg)
	if m.mode != modePanes {
		t.Fatalf("mode %v after a create on the provisional path", m.mode)
	}
	// And it paints: the provisional path is the one every real session runs on.
	if out := ansi.Strip(m.render()); strings.TrimSpace(out) == "" {
		t.Fatal("the pane view is blank after creating a session")
	}
}

// TestTheNewSessionPromptSaysWhichDoorItOpens: the two doors do different things
// with the typed text — a name for an hv-owned pane, an initial prompt for a
// background agent. A one-line box that does not say which is open is how a user
// types a sentence meaning it as a prompt and gets a session named after it.
func TestTheNewSessionPromptSaysWhichDoorItOpens(t *testing.T) {
	owned := newModel(Options{Manager: newCreatingManager(t), Client: "test"})
	owned.mode = modePrompt
	left, _ := owned.footerRight()
	if !strings.Contains(left, "name") {
		t.Fatalf("the hv-owned prompt does not say the text is a name: %q", left)
	}
	if !strings.Contains(left, defaultPaneCommand[0]) {
		t.Fatalf("the hv-owned prompt does not say what will run: %q", left)
	}

	plain := newModel(Options{Runner: &recRunner{}})
	plain.mode = modePrompt
	left, _ = plain.footerRight()
	if !strings.Contains(left, "prompt") {
		t.Fatalf("the observer-only prompt stopped calling itself a prompt: %q", left)
	}
}

// TestTheHelpNamesBothNewSessionDoors: keys.go is one table and the `?` help
// reads it, so a binding whose behaviour depends on the daemon has to say so
// there. TestHelpCoversEveryBinding proves the table resolves; this proves the
// one row that now has two meanings describes both.
func TestTheHelpNamesBothNewSessionDoors(t *testing.T) {
	var desc string
	for _, b := range bindings {
		if b.act == actNew && b.desc != "" {
			desc = b.desc
		}
	}
	if desc == "" {
		t.Fatal("the new-session binding is undocumented")
	}
	for _, want := range []string{"pane", "background"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("the help for `n` does not mention %q: %q", want, desc)
		}
	}
}
