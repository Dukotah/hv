package agentapi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/pane"
)

// nocolorAPI is one agent showing Claude Code 2.1.354 at rest under NO_COLOR,
// as measured (internal/respond/testdata/screens/idle-nocolor-2.1.354.txt),
// with its box line replaced by box when box is not "".
func nocolorAPI(t *testing.T, box string) (*API, *screenConn) {
	rows := fixtureRows(t, "idle-nocolor-2.1.354")
	if box != "" {
		for i, l := range rows {
			if strings.HasPrefix(l, "❯") {
				rows[i] = box
			}
		}
	}
	c := &screenConn{snap: plainSnap(100, rows)}
	c.list = []daemon.SessionInfo{{ID: "s1", Name: "nc", Panes: []daemon.PaneInfo{{ID: "p1", PID: 10, Command: []string{"claude"}}}}}
	return &API{Conn: c}, c
}

// Issue #66: a fresh Claude agent under NO_COLOR=1 accepts hv send, although
// its placeholder is drawn as plain text.
func TestSendTypesOverAnUnstyledPlaceholder(t *testing.T) {
	api, c := nocolorAPI(t, "")
	res, err := api.Send(context.Background(), "nc", "add a docstring", SendOptions{})
	if err != nil {
		t.Fatalf("Send refused a fresh NO_COLOR agent: %v", err)
	}
	if !res.Sent || len(c.pastes) != 1 {
		t.Fatalf("res = %+v pastes %q", res, c.pastes)
	}
}

// A real draft under NO_COLOR is still refused.
func TestSendRefusesAnUnstyledDraft(t *testing.T) {
	for _, box := range []string{"❯ hello there", `❯ Try "refactor <filepath>" and then push`, "❯ Try refactoring"} {
		api, c := nocolorAPI(t, box)
		if _, err := api.Send(context.Background(), "nc", "add a docstring", SendOptions{}); !errors.Is(err, ErrRefused) {
			t.Fatalf("box %q: err = %v, want ErrRefused", box, err)
		}
		if len(c.pastes) != 0 || len(c.keys) != 0 {
			t.Fatalf("box %q: typed anyway", box)
		}
	}
}

// With colour on, the faint test decides: the same placeholder text drawn
// unfaint on a styled screen is something a person typed.
func TestSendRefusesPlaceholderTextTypedOnAStyledScreen(t *testing.T) {
	api, c := claudeAPI(claudeIdleWith(`Try "refactor <filepath>"`, pane.Style{}))
	c.snap.Grid[0] = pane.RowFromCells([]pane.Cell{{Content: "●", Width: 1, Style: pane.Style{Attrs: pane.AttrBold}}})
	if _, err := api.Send(context.Background(), "pt-alpha", "add a docstring", SendOptions{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want ErrRefused", err)
	}
}
