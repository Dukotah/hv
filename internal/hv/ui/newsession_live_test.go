package ui

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/rank"
	"github.com/Dukotah/hv/internal/hv/session"
)

// Every other test of the `n` door runs against a fake Manager, and a fake
// Manager agrees with whatever the Console asks it for. The three things a user
// actually experiences when they press `n` are not in that agreement:
//
//   - a real process starts, in the directory the Console chose;
//   - its output reaches the screen without the user touching the keyboard;
//   - when it dies, the frame says how.
//
// This file runs those against the real session.Mux, with a real PTY and a real
// child, because "the fake was asked for the right thing" and "the user got a
// working pane" are different claims and only the second one is the feature.

// liveCommand points defaultPaneCommand at something that exists on this
// machine for the duration of one test. `claude` is the product default and is
// not installed on CI, so the default is swapped rather than assumed; what is
// under test is the path, not the binary.
func liveCommand(t *testing.T, argv ...string) {
	t.Helper()
	// These tests drive a real Mux, a real PTY and a real child, and the child
	// they drive is a POSIX shell. There is no honest cmd.exe transliteration of
	// "exec cat" or "exit 3", and inventing one would test a different thing
	// while claiming to test this one. What they prove — that the Console's
	// create path reaches a real Manager, repaints without a keystroke, and
	// reports a real exit code — is proven on Unix and covered on every platform
	// by the fake-Manager tests beside them.
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell as the pane's child; the same wiring is covered by the fake-Manager tests")
	}
	prev := defaultPaneCommand
	defaultPaneCommand = argv
	t.Cleanup(func() { defaultPaneCommand = prev })
}

// liveConsole is a Console wired to a real Mux, focused on a row in dir.
func liveConsole(t *testing.T, dir string) (*model, *session.Mux) {
	t.Helper()
	mux := session.New()
	t.Cleanup(func() { _ = mux.Close() })
	m := newModel(Options{Manager: mux, Client: "live"})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 25})
	m.items = []rank.Item{{
		Session: fleet.Session{ID: "row", Name: "row", CWD: dir, Kind: fleet.KindBackground},
		Bucket:  rank.BucketBlocked, Why: "because",
	}}
	m.focusID = "row"
	return m, mux
}

// pumpFrames drives the repaint loop by hand until want shows up in the frame,
// and returns the last frame either way. Real output arrives from a PTY on
// another goroutine, so the only honest assertion is "within a bounded wait".
func pumpFrames(t *testing.T, m *model, want string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		m.Update(paneTickMsg(time.Now()))
		out = ansi.Strip(m.render())
		if strings.Contains(out, want) {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	return out
}

// TestNewSessionRunsARealAgentInTheChosenDirectory is the end-to-end claim the
// unit tests cannot make: `n` has to leave the user looking at a live pane whose
// process is running where they were standing.
//
// The directory half is not cosmetic. An agent started in the wrong directory
// reads the wrong repository and is worse than one that failed to start, because
// it looks like it worked. A fake Manager records CreateSpec.First.Dir and can
// never tell us whether anything honours it, so this asks the real Mux by
// putting a uniquely named file in the directory and making the child list it.
func TestNewSessionRunsARealAgentInTheChosenDirectory(t *testing.T) {
	dir := t.TempDir()
	const marker = "hv-cwd-marker"
	if err := os.WriteFile(filepath.Join(dir, marker), nil, 0o600); err != nil {
		t.Fatalf("seeding the directory: %v", err)
	}
	// `cat` keeps the child alive, so this is a LIVE pane when it is asserted
	// on, not a corpse whose last frame happens to still be on screen.
	liveCommand(t, "sh", "-c", "ls; exec cat")

	m, _ := liveConsole(t, dir)
	msg, ok := typeNewSession(t, m, "live one")().(newSessionMsg)
	if !ok {
		t.Fatalf("want a newSessionMsg, got %T", msg)
	}
	if msg.Err != nil {
		t.Fatalf("the real manager refused to create a session: %v", msg.Err)
	}
	m.Update(msg)
	if m.mode != modePanes {
		t.Fatalf("mode %v after a live create", m.mode)
	}

	out := pumpFrames(t, m, marker)
	if !strings.Contains(out, marker) {
		t.Fatalf("the new pane never showed its own directory's contents, so either nothing ran or it ran somewhere else:\n%s", out)
	}
	if strings.Contains(out, "EXITED") {
		t.Fatalf("a pane running `cat` is reported as dead:\n%s", out)
	}
}

// TestANewSessionsPaneRepaintsWithoutAKeystroke protects the repaint loop the
// create path is responsible for starting.
//
// The Inbox is not ticking: paneTickMsg is only rescheduled while the Console is
// in modePanes, so when `n` switches modes from the Inbox nothing is driving
// repaints yet. If this path does not start the tick, the user lands in a pane
// view that shows the frame it was built with and then NOTHING — the agent's
// whole startup is invisible until some unrelated keystroke happens to provoke a
// render. That is indistinguishable from a hung agent.
func TestANewSessionsPaneRepaintsWithoutAKeystroke(t *testing.T) {
	liveCommand(t, "sh", "-c", "exec cat")
	m, _ := liveConsole(t, t.TempDir())
	msg := typeNewSession(t, m, "ticking")().(newSessionMsg)
	if msg.Err != nil {
		t.Fatalf("create failed: %v", msg.Err)
	}

	_, cmd := m.Update(msg)
	if cmd == nil {
		t.Fatal("the create handler returned no command at all, so nothing repaints the pane the user is now looking at")
	}
	if !yieldsPaneTick(t, cmd, 4) {
		t.Fatal("entering the pane view from a create never produces a paneTickMsg: the new pane is painted once and then frozen")
	}
}

// yieldsPaneTick runs cmd, flattening tea.Batch up to depth levels, and reports
// whether any branch of it produces a paneTickMsg.
func yieldsPaneTick(t *testing.T, cmd tea.Cmd, depth int) bool {
	t.Helper()
	if cmd == nil || depth == 0 {
		return false
	}
	switch msg := cmd().(type) {
	case paneTickMsg:
		return true
	case tea.BatchMsg:
		for _, sub := range msg {
			if yieldsPaneTick(t, sub, depth-1) {
				return true
			}
		}
	}
	return false
}

// TestANewSessionIsAnOwnedRowBeforeTheNextPoll. The Inbox decides between
// rendering a session in-process and handing the terminal to it by looking the
// row up in m.owned, and that table is otherwise only filled by the ownersCmd
// poll. Between the create and the next poll the user is one `esc` and one
// `enter` away from a session hv demonstrably owns — and would get the Phase 1
// handoff, which for an hv-owned session means the "owned by another terminal,
// nothing to attach to" dead end.
func TestANewSessionIsAnOwnedRowBeforeTheNextPoll(t *testing.T) {
	mgr := newCreatingManager(t)
	m := newModel(Options{Manager: mgr, Client: "test"})

	msg := typeNewSession(t, m, "mine")().(newSessionMsg)
	m.Update(msg)

	// The fleet discovers sessions by its own means, so a row may match on any
	// identity the create gave us: the id the Manager assigned, or the name the
	// user typed.
	for _, row := range []fleet.Session{
		{ID: string(msg.ID), Name: "whatever"},
		{ID: "some-tmux-id", Name: "mine"},
	} {
		id, ok := m.ownedSession(row)
		if !ok {
			t.Fatalf("a session this Console just created is not recognised as owned via %+v", row)
		}
		if id != msg.ID {
			t.Fatalf("row %+v resolved to session %q, want %q", row, id, msg.ID)
		}
	}
}

// TestARealAgentsDeathIsReportedWithItsRealExitCode closes the loop on the exit
// status work: every other test of it hands the renderer a PaneInfo it wrote
// itself, which proves the renderer's rules and nothing about whether a real
// dead child arrives carrying the fields those rules read. If the Mux reported
// no code, "failed, exit 3" would be "ok, exit 0" — the renderer would be
// correct and the screen would still be lying.
func TestARealAgentsDeathIsReportedWithItsRealExitCode(t *testing.T) {
	liveCommand(t, "sh", "-c", "exit 3")
	m, _ := liveConsole(t, t.TempDir())
	msg := typeNewSession(t, m, "doomed")().(newSessionMsg)
	if msg.Err != nil {
		t.Fatalf("create failed: %v", msg.Err)
	}
	m.Update(msg)

	out := pumpFrames(t, m, "EXITED")
	if !strings.Contains(out, "EXITED") {
		t.Fatalf("a child that exited 3 is still shown as running:\n%s", out)
	}
	if !strings.Contains(out, "exit 3") {
		t.Fatalf("a real child's exit status never reached the screen:\n%s", out)
	}
	if !strings.Contains(out, "failed") {
		t.Fatalf("a real crash is not flagged as one:\n%s", out)
	}
	if strings.Contains(out, "exit 0") || strings.Contains(out, "unknown") {
		t.Fatalf("a real crash was reported as clean or unexplained:\n%s", out)
	}
}

// TestARealAgentThatFinishesCleanlyIsNotCalledAFailure is the other direction,
// and it is the one that catches a Mux that leaves ExitCode at its zero value by
// accident: there, every death would read as "ok, exit 0" and this test would
// pass for the wrong reason — which is why its crashing twin above runs too.
func TestARealAgentThatFinishesCleanlyIsNotCalledAFailure(t *testing.T) {
	liveCommand(t, "sh", "-c", "exit 0")
	m, _ := liveConsole(t, t.TempDir())
	msg := typeNewSession(t, m, "done")().(newSessionMsg)
	if msg.Err != nil {
		t.Fatalf("create failed: %v", msg.Err)
	}
	m.Update(msg)

	out := pumpFrames(t, m, "EXITED")
	if !strings.Contains(out, "EXITED") {
		t.Fatalf("a child that exited is still shown as running:\n%s", out)
	}
	if strings.Contains(out, "failed") {
		t.Fatalf("a clean finish is reported as a failure:\n%s", out)
	}
}
