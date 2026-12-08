package pane

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// THE PERMANENT GATE.
//
// Zellij's native Windows port shipped with multi-line paste broken: each pasted
// line submits separately (zellij#3865), which makes a multiplexer useless for
// agent work — you cannot paste a stack trace, a diff or a three-line
// instruction into a coding agent if the first line is sent the moment it
// arrives. hv's Phase 0 spike proved charmbracelet/x/vt does not have that bug.
// docs/ROADMAP.md makes it a permanent gate.
//
// Phase 0 proved it with spike/pty-render, a throwaway binary. This is the same
// proof through the shipping code path: a real `claude` process, in a real PTY,
// rendered by [VT] behind [PaneBackend], pasted into through [VT.Paste].
//
// # Why this is not mocked
//
// Every component between the keystroke and the grid can be correct in
// isolation and wrong together. The emulator can bracket the paste correctly
// while the pane fails to drain its input pipe; the pane can drain correctly
// while the PTY lacks a controlling terminal and the agent renders at the wrong
// size. The gate is end-to-end because that is the only place the bug it guards
// against can be observed.
//
// # Isolation
//
// The test runs `claude` with its own HOME and its own CLAUDE_CONFIG_DIR under
// t.TempDir(), seeded with just enough config to reach the prompt. It therefore
// touches nothing in the developer's real ~/.claude, starts no session against
// the real config, and needs no credentials — the agent shows "Not logged in"
// and still renders its full input box, which is all the gate is about. Several
// real Claude Code sessions run on the machine this was written on, and this
// test is invisible to them.
//
// It skips cleanly when the binary is absent or under -short, so CI without
// `claude` is not red.

// claudeGateTimeout bounds the whole interaction. Claude Code's startup is
// seconds, not milliseconds, and the test polls rather than sleeps, so this is a
// ceiling and not a cost.
const claudeGateTimeout = 60 * time.Second

func TestGateMultiLinePasteIntoRealClaudeCode(t *testing.T) {
	if testing.Short() {
		t.Skip("the paste gate drives a real agent TUI; -short skips it")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("the claude binary is not on this machine, so the ADR-001 paste gate cannot run here")
	}

	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	work := filepath.Join(home, "work")
	for _, d := range []string{cfg, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Seed the ISOLATED config so the agent reaches its prompt instead of its
	// onboarding flow. Nothing here is read from, or written to, the real
	// ~/.claude: home and cfg are both inside t.TempDir().
	seed := map[string]any{
		"hasCompletedOnboarding": true,
		"theme":                  "dark",
		"projects": map[string]any{
			work: map[string]any{
				"hasTrustDialogAccepted":        true,
				"hasCompletedProjectOnboarding": true,
				"allowedTools":                  []string{},
				"history":                       []string{},
			},
		},
	}
	blob, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), blob, 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := Start(Config{
		Cols: 90, Rows: 22,
		Command: bin,
		Dir:     work,
		Env: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + home,
			"CLAUDE_CONFIG_DIR=" + cfg,
			"TERM=xterm-256color",
			"COLORTERM=truecolor",
			// Nothing in this test needs the network, and a test that quietly
			// phones home is a test nobody can run on a plane.
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	v := p.Backend().(*VT)

	// 1. Wait for the input box. The prompt marker plus the status line is the
	//    signal that the TUI has finished painting and is accepting input.
	deadline := time.Now().Add(claudeGateTimeout)
	var rows []string
	for {
		rows = gridRows(v)
		if promptRow(rows) >= 0 && anyRowContains(rows, "shift+tab") {
			break
		}
		if answerTrustPromptIfPresent(p, rows) {
			continue
		}
		if time.Now().After(deadline) {
			t.Fatalf("claude never reached its prompt within %s; grid was:%s", claudeGateTimeout, dumpGrid(rows))
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 2. The agent is a full-screen TUI. If this is wrong, the whole pane engine
	//    is rendering the wrong buffer.
	if !v.AltScreen() {
		t.Error("claude is running but AltScreen() is false; every coding agent lives on the alt screen")
	}
	// 3. It must have asked for bracketed paste. If it has not, x/vt is right to
	//    send the bare text and the gate below would be testing nothing.
	if !v.Modes().BracketedPaste {
		t.Fatalf("claude did not enable DECSET 2004; the gate cannot be asserted. Modes: %+v", v.Modes())
	}

	beforeHeight := inputBoxHeight(rows)
	t.Logf("input box before the paste: %d row(s)\n%s", beforeHeight, dumpGrid(rows))

	// 4. THE PASTE. Three lines, one call, through the shipping backend.
	const (
		l1 = "alpha one"
		l2 = "bravo two"
		l3 = "charlie three"
	)
	if err := v.Paste([]byte(l1 + "\n" + l2 + "\n" + l3)); err != nil {
		t.Fatal(err)
	}

	// 5. Wait for all three lines to be on screen, then let it settle: the
	//    failure mode being guarded against is the agent SUBMITTING early, and a
	//    submission takes a moment to appear. Asserting the instant the third
	//    line lands would pass even if line one had already been sent.
	for {
		rows = gridRows(v)
		if anyRowContains(rows, l3) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pasted text never appeared; grid was:%s", dumpGrid(rows))
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond)
	rows = gridRows(v)
	grid := dumpGrid(rows)
	t.Logf("input box after the paste: %d row(s)\n%s", inputBoxHeight(rows), grid)

	// 6. ONE THREE-ROW PROMPT. The three lines must be on three CONSECUTIVE
	//    rows, in order, with the prompt marker on the first of them.
	r1 := rowIndexContaining(rows, l1)
	r2 := rowIndexContaining(rows, l2)
	r3 := rowIndexContaining(rows, l3)
	if r1 < 0 || r2 < 0 || r3 < 0 {
		t.Fatalf("not all three pasted lines are on screen (rows %d/%d/%d):%s", r1, r2, r3, grid)
	}
	if r2 != r1+1 || r3 != r2+1 {
		t.Fatalf("the three pasted lines are on rows %d, %d and %d, not three consecutive rows: "+
			"a multi-line paste was broken apart:%s", r1, r2, r3, grid)
	}
	if !strings.Contains(rows[r1], "❯") {
		t.Errorf("row %d holds the first pasted line but not the prompt marker; "+
			"the paste may have landed in the transcript rather than the input box:%s", r1, grid)
	}

	// 7. UNSUBMITTED. A submitted prompt moves the text into the transcript and
	//    puts the agent to work: the interrupt hint appears and the input box
	//    empties. Either is proof the paste was submitted.
	for _, marker := range []string{"esc to interrupt", "Interrupt", "tokens"} {
		if anyRowContains(rows, marker) {
			t.Fatalf("the grid shows %q: the paste was SUBMITTED instead of being left in the prompt. "+
				"This is zellij#3865 and it means hv may not ship:%s", marker, grid)
		}
	}

	// 8. THE INPUT BOX GREW. One row before, at least three after. This is the
	//    visible signature of a single multi-line prompt, as opposed to three
	//    lines that were each sent and echoed.
	afterHeight := inputBoxHeight(rows)
	if afterHeight < 3 {
		t.Fatalf("the input box is %d row(s) after a three-line paste, want at least 3:%s", afterHeight, grid)
	}
	if beforeHeight > 0 && afterHeight <= beforeHeight {
		t.Fatalf("the input box did not grow (%d -> %d rows) for a three-line paste:%s",
			beforeHeight, afterHeight, grid)
	}
}

// gridRows reads the pane's visible grid as plain text, one string per row.
//
// It goes through [PaneBackend.Cell] rather than through x/vt's Render(), on
// purpose: Cell is what hv's renderer paints from, so the gate asserts on the
// same view of the grid the user will actually see. A width-0 cell is the
// continuation half of a wide cluster and contributes nothing, exactly as a
// renderer must treat it.
func gridRows(v *VT) []string {
	cols, rows := v.Size()
	out := make([]string, 0, rows)
	var b strings.Builder
	for y := 0; y < rows; y++ {
		b.Reset()
		for x := 0; x < cols; x++ {
			c, ok := v.Cell(x, y)
			if !ok {
				break
			}
			switch {
			case c.Width == 0 && c.Content == "":
				// Continuation of the wide cluster to the left: not painted.
			case c.Content == "":
				b.WriteByte(' ')
			default:
				b.WriteString(c.Content)
			}
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	return out
}

func dumpGrid(rows []string) string {
	var b strings.Builder
	for i, r := range rows {
		b.WriteString("\n")
		b.WriteString(pad2(i))
		b.WriteString(" |")
		b.WriteString(r)
		b.WriteString("|")
	}
	return b.String()
}

func pad2(n int) string {
	s := itoa(n)
	for len(s) < 2 {
		s = " " + s
	}
	return s
}

// answerTrustPromptIfPresent answers Claude Code's "Quick safety check: Is this
// a project you created or one you trust?" folder-trust dialog, and reports
// whether it did.
//
// This exists because the gate could not run on WINDOWS at all without it. The
// dialog appears when the agent starts in a directory its config has never
// seen, which a t.TempDir() always is; on the Linux dev box the test's throwaway
// CLAUDE_CONFIG_DIR happened not to produce it, so the gate — the one test this
// whole project exists to pass — silently never ran on the platform the owner
// uses. It timed out after a minute staring at a dialog nobody answered.
//
// The default is "No, exit", so the answer is one Down then Enter. Writing raw
// bytes rather than SendKey is deliberate: this is the same path a real
// keystroke takes through the PTY, and the gate must not depend on the
// emulator's key encoder being right to get as far as its own assertions.
func answerTrustPromptIfPresent(p *Pane, rows []string) bool {
	if !anyRowContains(rows, "Yes, I trust this folder") {
		return false
	}
	_, _ = p.Write([]byte("\x1b[B"))
	time.Sleep(150 * time.Millisecond)
	_, _ = p.Write([]byte("\r"))
	return true
}

func anyRowContains(rows []string, sub string) bool { return rowIndexContaining(rows, sub) >= 0 }

func rowIndexContaining(rows []string, sub string) int {
	for i, r := range rows {
		if strings.Contains(r, sub) {
			return i
		}
	}
	return -1
}

// promptRow finds the row holding Claude Code's prompt marker.
func promptRow(rows []string) int { return rowIndexContaining(rows, "❯") }

// inputBoxHeight counts the rows inside the horizontal rules that bracket the
// input box: the box is drawn as a rule, N rows of prompt, a rule.
//
// It returns 0 when the box cannot be located, which the caller treats as
// "unknown" rather than as a failure — the gate's real assertions are the three
// consecutive rows and the absence of a submission, and a box-drawing change in
// a future Claude Code release must not turn the gate red for the wrong reason.
func inputBoxHeight(rows []string) int {
	p := promptRow(rows)
	if p < 0 {
		return 0
	}
	top := -1
	for i := p - 1; i >= 0; i-- {
		if isRule(rows[i]) {
			top = i
			break
		}
	}
	bottom := -1
	for i := p + 1; i < len(rows); i++ {
		if isRule(rows[i]) {
			bottom = i
			break
		}
	}
	if top < 0 || bottom < 0 {
		return 0
	}
	return bottom - top - 1
}

// isRule reports whether a row is one of the TUI's horizontal rules: a long run
// of a single box-drawing character and nothing else.
func isRule(row string) bool {
	trimmed := strings.TrimSpace(row)
	if len([]rune(trimmed)) < 10 {
		return false
	}
	var first rune
	for i, r := range trimmed {
		if i == 0 {
			first = r
			if !isBoxDrawing(r) {
				return false
			}
			continue
		}
		if r != first {
			return false
		}
	}
	return true
}

func isBoxDrawing(r rune) bool { return r >= 0x2500 && r <= 0x257f }
