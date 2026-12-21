package ui

import (
	"testing"

	"github.com/Dukotah/hv/internal/roster"
)

func TestRestoreBackgroundNotice(t *testing.T) {
	const notice = "api is running in the background (claude attach job42)"
	msg := restoredMsg{background: []string{notice}}
	if got := msg.summary(); got != notice {
		t.Fatalf("restore reported %q, want %q", got, notice)
	}
}

// TestRBringsAnAgentBackAtTheSizeItHad: R in the Console is the third way back
// for a lost agent (#38), after `hv restore` and `hv restart`, and must start
// it at the size the roster recorded. An entry from an older roster, with no
// size, still starts at the Console's own.
func TestRBringsAnAgentBackAtTheSizeItHad(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name               string
		cols, rows         int
		wantCols, wantRows int
	}{
		{"recorded size", 110, 32, 110, 32},
		{"no size recorded", 0, 0, -1, -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mgr := newCreatingManager(t)
			m := newModel(Options{Manager: mgr, Client: "test", Lost: []roster.Entry{
				{Name: "api", Dir: dir, Command: []string{"sleep", "600"}, Cols: c.cols, Rows: c.rows},
			}})
			m.width, m.height = 120, 40
			wantCols, wantRows := c.wantCols, c.wantRows
			if wantCols < 0 {
				wantCols, wantRows = m.panes.drawSize(m.width, m.height)
			}
			cmd := m.restoreCmd()
			if cmd == nil {
				t.Fatal("R offered nothing to bring back")
			}
			if msg, ok := cmd().(restoredMsg); !ok || msg.back != 1 {
				t.Fatalf("restore = %+v, want one agent back", msg)
			}
			if got := mgr.spec(t); got.Cols != wantCols || got.Rows != wantRows {
				t.Fatalf("the agent was started at %dx%d, want %dx%d", got.Cols, got.Rows, wantCols, wantRows)
			}
		})
	}
}
