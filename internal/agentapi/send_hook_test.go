package agentapi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
)

// plainSnap is rows as an unstyled snapshot.
func plainSnap(cols int, rows []string) *pane.Snapshot {
	grid := make([]pane.Row, 0, len(rows))
	for _, s := range rows {
		var cells []pane.Cell
		for _, r := range s {
			cells = append(cells, pane.Cell{Content: string(r), Width: 1})
		}
		grid = append(grid, pane.RowFromCells(cells))
	}
	return &pane.Snapshot{Cols: cols, Rows: len(grid), Grid: grid}
}

// claudeBusyLooking is internal/respond/testdata/screens/working.txt: the turn
// footer and a spinner line still drawn above an empty box.
func claudeBusyLooking() *pane.Snapshot {
	rule := strings.Repeat("─", 60)
	return plainSnap(60, []string{
		"⏺ Reading internal/session/agent_state.go",
		"",
		"✻ Thinking… (12s · ↑ 1.2k tokens)",
		"",
		rule,
		"❯",
		rule,
		"  ⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt",
	})
}

func hooksSay(st fleet.State, why string) func(context.Context) []fleet.Session {
	return func(context.Context) []fleet.Session {
		return []fleet.Session{{ID: "hook:u", PID: 10, State: st, StateReason: why, Harness: "claude-code"}}
	}
}

// Issue #47: with hv's hooks installed, Claude Code's own Stop says the turn
// ended, and hv send believes it over a screen that still looks busy.
func TestSendTrustsAHookReportedStop(t *testing.T) {
	api, c := claudeAPI(claudeBusyLooking())
	if _, err := api.Send(context.Background(), "pt-alpha", "next task", SendOptions{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("without a hook: err = %v, want the busy screen refused", err)
	}

	api.Hooks = hooksSay(fleet.StateIdle, "Stop: the agent reached the end of its turn")
	res, err := api.Send(context.Background(), "pt-alpha", "next task", SendOptions{})
	if err != nil {
		t.Fatalf("Send after a hook Stop: %v", err)
	}
	if !res.Sent || len(c.pastes) != 1 {
		t.Fatalf("res = %+v, pastes %q", res, c.pastes)
	}
	if !strings.Contains(res.Rest, "hook reports idle") {
		t.Errorf("Rest = %q, want it to say the hook decided", res.Rest)
	}
}

func TestSendRefusesWhileTheHookSaysWorking(t *testing.T) {
	api, c := claudeAPI(claudeIdleWith("", pane.Style{}))
	api.Hooks = hooksSay(fleet.StateWorking, "UserPromptSubmit: the human submitted a prompt")
	_, err := api.Send(context.Background(), "pt-alpha", "next task", SendOptions{})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "hook reports working") {
		t.Fatalf("err = %v, want a refusal naming the hook", err)
	}
	if len(c.pastes) != 0 || len(c.keys) != 0 {
		t.Fatalf("typed anyway: %q %v", c.pastes, c.keys)
	}
}
