package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// A dead pane's status is the answer to the only question a user asks about one:
// did my agent finish, or did it fall over? session.PaneInfo.ExitCode is where
// that answer lives (-1 unknown or signalled, 0 an observed success, >0 a real
// status), and until this lane the pane view had it and showed none of it: every
// exit without an ExitErr rendered as the literal words "exit 0", so a crash
// with no error string and a clean finish were the same line of text.

// paneFrameFor renders a one-pane session whose pane has exited as described.
// One pane so the border caption has the width to say everything it has to say;
// the multi-pane truncation case is TestExitedPaneSaysWhy's.
func paneFrameFor(t *testing.T, pi session.PaneInfo) string {
	t.Helper()
	m := newFakeManager(t, 1, 80, 25)
	m.panes[0].Exited = true
	m.panes[0].ExitCode = pi.ExitCode
	m.panes[0].ExitErr = pi.ExitErr
	pv := openView(t, m, 80, 25)
	return ansi.Strip(pv.render())
}

func TestContinueRefusedInBackground(t *testing.T) {
	m := newFakeManager(t, 1, 100, 25)
	m.panes[0].Exited = true
	m.panes[0].ExitCode = 1
	m.panes[0].Command = []string{"claude", "--continue"}
	be := m.backends[m.panes[0].ID].(*pane.Fake)
	writeRow(be, 0, "Your most recent conversation is running in the background (session abc).")
	writeRow(be, 1, "Use `claude agents` to find and attach to it.")
	for _, w := range []int{80, 100} {
		pv := openView(t, m, w, 25)
		console := ownedConsole(t, m)
		console.width, console.height = w, 25
		console.enterPanes(m.id)
		// The tab strip and the plain status row have different space budgets.
		for _, frame := range []string{pv.render(), console.render()} {
			status := ansi.Strip(lastLine(frame))
			if !strings.Contains(status, "background") || !strings.Contains(status, "claude agents · ctrl+] x close") || strings.Contains(status, "restart") {
				t.Errorf("w=%d: want background and close hints, not restart: %q", w, status)
			}
			if w == 100 && !strings.Contains(status, "running in background · claude agents · ctrl+] x closes it") {
				t.Errorf("missing full refusal and close hint: %q", status)
			}
			if got := displayWidth(status); got != w {
				t.Errorf("w=%d: status is %d cells: %q", w, got, status)
			}
		}
	}
}

// TestACleanExitAndACrashDoNotLookAlike. Both are "the pane stopped", and that
// is where the resemblance has to end: one means the user's work finished and
// the other means it did not, and they are told apart at a glance or not at all.
func TestACleanExitAndACrashDoNotLookAlike(t *testing.T) {
	clean := paneFrameFor(t, session.PaneInfo{ExitCode: 0})
	crash := paneFrameFor(t, session.PaneInfo{ExitCode: 3})

	if !strings.Contains(clean, "exit 0") {
		t.Fatalf("a clean exit does not say so:\n%s", clean)
	}
	if strings.Contains(clean, "failed") {
		t.Fatalf("a clean exit is reported as a failure:\n%s", clean)
	}
	if !strings.Contains(crash, "exit 3") {
		t.Fatalf("a crash loses its status code:\n%s", crash)
	}
	if !strings.Contains(crash, "failed") {
		t.Fatalf("a crash is not marked as one, so it reads like a clean finish:\n%s", crash)
	}
	// The distinction must be a WORD, not a colour: these frames are compared
	// with the escapes stripped, which is also what a NO_COLOR terminal shows.
	if clean == crash {
		t.Fatal("a clean exit and a crash render identically")
	}
}

// TestAnUnknownExitStatusIsNeverRenderedAsANumber. ExitCode is -1 when nobody
// knows, and -1 is not a status: a user who reads "exit -1" will go looking for
// a process that returned minus one, and PaneInfo's own doc says the code is
// kept out of ExitErr precisely so callers do not have to invent one.
func TestAnUnknownExitStatusIsNeverRenderedAsANumber(t *testing.T) {
	out := paneFrameFor(t, session.PaneInfo{ExitCode: -1})
	if strings.Contains(out, "-1") {
		t.Fatalf("an unknown status was rendered as a number:\n%s", out)
	}
	if !strings.Contains(out, "unknown") {
		t.Fatalf("an unknown status does not say it is unknown:\n%s", out)
	}
	if !strings.Contains(out, "failed") {
		t.Fatalf("an unexplained death is not flagged, so it reads as a clean finish:\n%s", out)
	}
}

// TestASignalledPaneSurfacesTheSignal. A signalled child has no status code at
// all — ExitCode is -1 — so ExitErr ("signal: killed") is the only place the
// reason exists. Dropping it in favour of the code turns the one informative
// case into "unknown".
func TestASignalledPaneSurfacesTheSignal(t *testing.T) {
	out := paneFrameFor(t, session.PaneInfo{ExitCode: -1, ExitErr: "signal: killed"})
	if !strings.Contains(out, "signal: killed") {
		t.Fatalf("a signalled pane does not say what killed it:\n%s", out)
	}
	if strings.Contains(out, "-1") {
		t.Fatalf("the unknown code leaked onto the screen:\n%s", out)
	}
	if strings.Contains(out, "unknown") {
		t.Fatalf("a known reason was reported as unknown:\n%s", out)
	}
}

// TestTheStatusBarCarriesTheFocusedPanesDeath. The border caption is truncated
// to the pane's own width, so at several panes it is the first thing to go — and
// the focused pane being dead is exactly why the user's typing does nothing.
// The status line is the one row that is always on screen.
func TestTheStatusBarCarriesTheFocusedPanesDeath(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	m.panes[0].Exited, m.panes[0].ExitCode = true, 2
	pv := openView(t, m, 80, 25)
	pv.render()
	status := ansi.Strip(pv.renderStatus())
	if !strings.Contains(status, "exit 2") || !strings.Contains(status, "failed") {
		t.Fatalf("the status bar does not report the focused pane's death: %q", status)
	}
}

// TestALivePaneIsNotReportedAsDead is the other direction, and it is the one a
// bug here would be embarrassing in: nothing about a running pane may hint that
// it stopped.
func TestALivePaneIsNotReportedAsDead(t *testing.T) {
	m := newFakeManager(t, 1, 80, 25)
	pv := openView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	for _, word := range []string{"EXITED", "exit 0", "failed"} {
		if strings.Contains(out, word) {
			t.Fatalf("a live pane's frame contains %q:\n%s", word, out)
		}
	}
}

// TestAnExitedPaneWithNoBackendReportsTheSameStatus: the Manager may have let
// the backend go, which leaves an empty rectangle and the status as the only
// thing to put in it. The two renderers must not disagree about whether the
// pane failed.
func TestAnExitedPaneWithNoBackendReportsTheSameStatus(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	m.panes[0].Exited, m.panes[0].ExitCode = true, 7
	m.noBackend["a"] = true
	pv := openView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "exit 7") || !strings.Contains(out, "failed") {
		t.Fatalf("a backend-less crash does not report its status:\n%s", out)
	}
}

// TestExitStatusRendersOnAManagerThatReportsNoGeometry: session.Mux implements
// neither PaneGeometry nor PaneLayout, so the provisional path is the one every
// real session renders through. A status shown only on the fake's path is a
// status no user sees.
func TestExitStatusRendersOnAManagerThatReportsNoGeometry(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25)
	m.panes[0].Exited, m.panes[0].ExitErr, m.panes[0].ExitCode = true, "signal: killed", -1
	pv := openPlainView(t, m, 80, 25)
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "signal: killed") {
		t.Fatalf("the provisional path loses the exit reason:\n%s", out)
	}
	if strings.Contains(out, "-1") {
		t.Fatalf("the provisional path leaked the unknown code:\n%s", out)
	}
}

// TestAChangedExitCodeForcesARepaint. A pane is reaped in two steps often
// enough to matter: Exited and a reason can arrive on different syncs. The
// repaint pass is damage-driven and a caption is only drawn on a full pass, so a
// code that changes with nothing else changing must still force one — otherwise
// the first, vaguer caption is the one the user keeps.
func TestAChangedExitCodeForcesARepaint(t *testing.T) {
	a := session.Info{Panes: []session.PaneInfo{{ID: "a", Exited: true, ExitCode: -1}}}
	b := session.Info{Panes: []session.PaneInfo{{ID: "a", Exited: true, ExitCode: 2}}}
	if sameShape(a, b) {
		t.Fatal("a changed exit code does not force a repaint, so the caption keeps the old status")
	}
}

// TestARealCrashsCodeBeatsItsErrorString pins the precedence between the two
// fields, which is where this whole renderer was wrong.
//
// Every other test here hands the renderer a PaneInfo it wrote itself, and the
// shapes it writes are not the shapes a real child produces. internal/pane
// fills BOTH fields for an ordinary non-zero exit: ExitCode from
// *exec.ExitError and ExitErr from that same error's text, which is the string
// "exit status 3". So the real crash — the common case, the one this lane exists
// to make legible — arrived with an ExitErr, took the ExitErr-first branch, and
// rendered as "EXITED: exit status 3": no "failed", and a status bar line too
// long to survive truncation. "failed, exit 3" was reachable only from a
// synthetic PaneInfo with a code and no error, which nothing produces.
//
// The signalled case is the one that still needs ExitErr, and it is the one
// case where there is no code to prefer, so both can be had.
func TestARealCrashsCodeBeatsItsErrorString(t *testing.T) {
	// Exactly what internal/pane reports for `sh -c 'exit 3'`.
	crash := session.PaneInfo{Exited: true, ExitCode: 3, ExitErr: "exit status 3"}
	if got := exitReason(crash); got != "failed, exit 3" {
		t.Fatalf("a real crash's caption is %q; a caption that does not say \"failed\" reads like a finished job", got)
	}
	if got := exitSummary(crash); got != "failed: exit 3" {
		t.Fatalf("a real crash's status line is %q, which is longer than the row has room for and says less", got)
	}

	out := paneFrameFor(t, crash)
	if !strings.Contains(out, "failed") || !strings.Contains(out, "exit 3") {
		t.Fatalf("the frame for a real crash does not report it as one:\n%s", out)
	}

	// And the signalled case, which has no code, keeps its reason.
	signalled := session.PaneInfo{Exited: true, ExitCode: -1, ExitErr: "signal: killed"}
	if got := exitReason(signalled); got != "signal: killed" {
		t.Fatalf("a signalled pane's caption is %q, want the signal", got)
	}

	// An error string with a 0 code contradicts PaneInfo's own doc, and the safe
	// reading of a contradiction is never "ok".
	odd := session.PaneInfo{Exited: true, ExitCode: 0, ExitErr: "exit status 1"}
	if got := exitReason(odd); strings.Contains(got, "ok") {
		t.Fatalf("a pane with an error string is called %q", got)
	}
}
