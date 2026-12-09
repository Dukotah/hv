package agentapi

import (
	"context"
	"errors"
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/pane"
)

// screenConn is a daemon with one session whose pane shows a fixed snapshot,
// and which records what is typed into it.
type screenConn struct {
	fakeConn
	snap   *pane.Snapshot
	pastes [][]byte
	keys   []pane.KeyEvent
}

func (c *screenConn) FetchSnapshot(context.Context, daemon.SnapshotFetchRequest) (daemon.SnapshotFetchResponse, error) {
	b, err := pane.EncodeSnapshot(c.snap)
	return daemon.SnapshotFetchResponse{Encoded: b}, err
}

func (c *screenConn) WritePane(_ context.Context, _, _ string, data []byte, _ bool) (int, error) {
	c.pastes = append(c.pastes, append([]byte(nil), data...))
	return len(data), nil
}

func (c *screenConn) SendPaneKey(_ context.Context, _, _ string, k pane.KeyEvent) error {
	c.keys = append(c.keys, k)
	return nil
}

// claudeIdleWith is Claude Code 2.1.339 at rest after a turn, as captured under
// hv on Windows, with box holding the given text in the given style.
func claudeIdleWith(box string, st pane.Style) *pane.Snapshot {
	const cols = 60
	plain := func(s string) pane.Row {
		var cells []pane.Cell
		for _, r := range s {
			cells = append(cells, pane.Cell{Content: string(r), Width: 1})
		}
		return pane.RowFromCells(cells)
	}
	rule := ""
	for range cols {
		rule += "─"
	}
	prompt := []pane.Cell{{Content: "❯", Width: 1}, {Content: " ", Width: 1}}
	for _, r := range box {
		prompt = append(prompt, pane.Cell{Content: string(r), Width: 1, Style: st})
	}
	grid := []pane.Row{
		plain("● Created fizzbuzz.py and test_fizzbuzz.py; both tests pass."),
		plain(""),
		plain("✻ Cooked for 7s · done 7:47 PM"),
		plain(""),
		plain(rule),
		pane.RowFromCells(prompt),
		plain(rule),
		plain("  ⏸ manual mode on · ? for shortcuts"),
	}
	return &pane.Snapshot{Cols: cols, Rows: len(grid), Grid: grid}
}

func claudeAPI(snap *pane.Snapshot) (*API, *screenConn) {
	c := &screenConn{snap: snap}
	c.list = []daemon.SessionInfo{{ID: "s1", Name: "pt-alpha", Panes: []daemon.PaneInfo{{ID: "p1", PID: 10, Command: []string{"claude"}}}}}
	return &API{Conn: c}, c
}

// Claude Code shows a suggested next prompt, drawn faint, in its input box after
// most turns. That is not a draft: refusing it made `hv wait -for idle` followed
// by `hv send` fail on almost every real Claude agent.
func TestSendTypesOverAFaintSuggestion(t *testing.T) {
	api, c := claudeAPI(claudeIdleWith("commit this", pane.Style{Attrs: pane.AttrFaint}))
	res, err := api.Send(context.Background(), "pt-alpha", "add a docstring", SendOptions{})
	if err != nil {
		t.Fatalf("Send refused a box holding only a faint suggestion: %v (rest: %s)", err, res.Rest)
	}
	if !res.Sent || len(c.pastes) != 1 || string(c.pastes[0]) != "add a docstring" {
		t.Fatalf("res = %+v, pastes %q", res, c.pastes)
	}
}

// The same words typed by a person are drawn normally, and are a draft.
func TestSendStillRefusesARealDraft(t *testing.T) {
	api, c := claudeAPI(claudeIdleWith("commit this", pane.Style{}))
	_, err := api.Send(context.Background(), "pt-alpha", "add a docstring", SendOptions{})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("Send into a typed draft: err = %v, want ErrRefused", err)
	}
	if len(c.pastes) != 0 || len(c.keys) != 0 {
		t.Fatalf("typed anyway: %q %v", c.pastes, c.keys)
	}
}
