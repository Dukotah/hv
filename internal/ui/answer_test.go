package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
)

// SAFETY: every screen here is one of internal/respond's fixtures painted onto a
// pane.Fake, and every key lands in that Fake. Nothing reaches a real agent.

// promptScreen loads one of internal/respond's screen fixtures: the part below
// its "---" line, exactly as a pane renders it.
func promptScreen(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "respond", "testdata", "screens", name+".txt"))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	_, body, ok := strings.Cut(string(data), "\n---\n")
	if !ok {
		t.Fatalf("fixture %s: no --- line", name)
	}
	return strings.Split(strings.TrimRight(body, "\n"), "\n")
}

// paint replaces what the pane shows.
func paint(f *pane.Fake, lines []string) {
	cols, rows := f.Size()
	for y := 0; y < rows; y++ {
		for x := 0; x < cols; x++ {
			f.SetCell(x, y, pane.Cell{})
		}
	}
	for i, l := range lines {
		writeRow(f, i, l)
	}
}

// waitingRow is the scan's row for the agent in the fake's first pane.
func waitingRow(harnessID string) fleet.Session {
	return fleet.Session{
		ID: "pid:1000", PID: 1000, Harness: harnessID,
		Kind: fleet.KindInteractive, State: fleet.StateNeedsInput,
		StateReason: "test: waiting",
	}
}

// waitingConsole is a Console whose focused row is an agent hv runs, sitting on
// the given screen, with its prompt already read the way a focus change reads
// it.
func waitingConsole(t *testing.T, screen string, row fleet.Session) (*model, *pane.Fake) {
	t.Helper()
	mgr := newFakeManager(t, 1, 120, 30)
	mgr.snapshots = true
	f := mgr.fake("a")
	paint(f, promptScreen(t, screen))
	m := ownedConsole(t, mgr)
	m.width, m.height = 160, 30
	m.Update(scanned(row))
	m.focusID = row.ID
	readPrompt(m)
	return m, f
}

// readPrompt runs the focused row's prompt read and delivers it.
func readPrompt(m *model) {
	it, ok := focusedItem(m.visible(), m.focusID)
	if !ok {
		return
	}
	if cmd := m.peekCmd(it); cmd != nil {
		m.Update(cmd())
	}
}

func TestDetailPaneListsTheOptionsOfAWaitingAgent(t *testing.T) {
	m, _ := waitingConsole(t, "permission", waitingRow("claude-code"))
	frame := ansi.Strip(m.render())
	for _, want := range []string{
		"Do you want to proceed?",
		"1. Yes",
		"2. Yes, and don't ask again for: go test:*",
		"3. No, and tell Claude what to do differently (esc)",
		"p, then a number, answers it from here",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("detail pane does not show %q:\n%s", want, frame)
		}
	}
}

func TestPThenADigitAnswersWithThatOption(t *testing.T) {
	m, f := waitingConsole(t, "permission", waitingRow("claude-code"))

	m.Update(keyPress("p"))
	if m.mode != modeAnswer {
		t.Fatalf("p did not ask for an option (mode %v, status %q)", m.mode, m.status)
	}
	if got, _ := m.footerRight(); !strings.Contains(got, "answer demo: press 1-3") {
		t.Fatalf("footer = %q, want it to name the agent and the options", got)
	}
	if len(f.Keys) != 0 {
		t.Fatalf("p alone typed %v", f.Keys)
	}

	_, cmd := m.Update(keyPress("2"))
	if cmd == nil {
		t.Fatalf("2 started nothing (status %q)", m.status)
	}
	m.Update(cmd())

	want := []pane.KeyEvent{{Text: "2", Press: true}}
	if len(f.Keys) != 1 || f.Keys[0] != want[0] {
		t.Fatalf("keys sent = %+v, want exactly %+v", f.Keys, want)
	}
	if len(f.Pastes) != 0 || len(f.Written) != 0 {
		t.Fatalf("a menu answer is one key press; also pasted %q, wrote %q", f.Pastes, f.Written)
	}
	if m.mode != modeList || !strings.Contains(m.status, "answered demo: 2") {
		t.Fatalf("mode %v, status %q", m.mode, m.status)
	}
}

// Each refusal types nothing and says why in the status line.
func TestAnsweringFromTheInboxRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
		row    fleet.Session
		keys   []string
		// moveTo, when set, repaints the pane between p and the digit.
		moveTo string
		want   string
	}{
		{
			name: "no options hv can read", screen: "permission",
			// No manifest identified the agent, so no rule can say what the
			// screen means, and there are no options to offer. p refuses
			// at once, so no digit can follow it.
			row: waitingRow(""), keys: []string{"p"},
			want: "could not read options",
		},
		{
			name: "an option the menu does not offer", screen: "permission",
			row: waitingRow("claude-code"), keys: []string{"p", "7"},
			want: "does not offer option 7",
		},
		{
			name: "an agent hv has no pane for", screen: "permission",
			row: fleet.Session{
				ID: "elsewhere", PID: 4242, Harness: "claude-code",
				Kind: fleet.KindInteractive, State: fleet.StateNeedsInput,
			},
			keys: []string{"p"},
			want: "not in an hv pane",
		},
		{
			name: "a menu that changed after it was read", screen: "permission",
			row: waitingRow("claude-code"), keys: []string{"p", "1"},
			moveTo: "permission-two-option",
			want:   "prompt changed",
		},
		{
			name: "esc", screen: "permission",
			row: waitingRow("claude-code"), keys: []string{"p", "esc"},
			want: "nothing was typed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := waitingConsole(t, tc.screen, tc.row)
			var cmd tea.Cmd
			for i, k := range tc.keys {
				if i == 1 && tc.moveTo != "" {
					paint(f, promptScreen(t, tc.moveTo))
				}
				_, cmd = m.Update(keyPress(k))
			}
			if cmd != nil {
				if msg, ok := cmd().(answeredMsg); ok {
					m.Update(msg)
				}
			}
			if len(f.Keys) != 0 || len(f.Pastes) != 0 || len(f.Written) != 0 {
				t.Fatalf("typed keys %+v, pastes %q, bytes %q", f.Keys, f.Pastes, f.Written)
			}
			if !strings.Contains(m.status, tc.want) {
				t.Fatalf("status = %q, want it to say %q", m.status, tc.want)
			}
			if m.mode != modeList {
				t.Fatalf("left in mode %v", m.mode)
			}
		})
	}
}

// A digit with no `p` before it is still a row jump, and never an answer.
func TestADigitAloneNeverAnswers(t *testing.T) {
	m, f := waitingConsole(t, "permission", waitingRow("claude-code"))
	_, cmd := m.Update(keyPress("1"))
	if cmd != nil {
		if msg, ok := cmd().(answeredMsg); ok {
			t.Fatalf("1 alone answered: %+v", msg)
		}
	}
	if len(f.Keys) != 0 {
		t.Fatalf("1 alone typed %+v", f.Keys)
	}
}
