package agentapi

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/pane"
)

// fixtureRows reads one of internal/respond's screen fixtures: the "#" header
// and the --- line dropped, the screen as a pane renders it.
func fixtureRows(t *testing.T, name string) []string {
	t.Helper()
	b, err := os.ReadFile("../respond/testdata/screens/" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(b), "\n---\n")
	if !ok {
		t.Fatalf("fixture %s has no --- line", name)
	}
	return strings.Split(strings.TrimRight(body, "\n"), "\n")
}

// trustConn is a daemon whose one agent shows Claude Code 2.1.354's
// folder-trust dialog (measured), and whose menu cursor moves the way the real
// one does: down moves it to the next option, up back. stuck makes the cursor
// ignore arrow keys, for the "never pressed enter" path.
type trustConn struct {
	screenConn
	rows  []string
	at    int // the cursor's option, 0 or 1
	stuck bool
}

func newTrustConn(t *testing.T) *trustConn {
	c := &trustConn{rows: fixtureRows(t, "trust-folder-2.1.354")}
	c.list = []daemon.SessionInfo{{ID: "s1", Name: "pt-new", Panes: []daemon.PaneInfo{{ID: "p1", PID: 10, Command: []string{"claude"}}}}}
	c.redraw()
	return c
}

func (c *trustConn) redraw() {
	rows := append([]string(nil), c.rows...)
	for i, l := range rows {
		switch strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "❯")) {
		case "No, exit":
			rows[i] = "   No, exit"
			if c.at == 0 {
				rows[i] = " ❯ No, exit"
			}
		case "Yes, I trust this folder":
			rows[i] = "   Yes, I trust this folder"
			if c.at == 1 {
				rows[i] = " ❯ Yes, I trust this folder"
			}
		}
	}
	c.snap = plainSnap(100, rows)
}

func (c *trustConn) SendPaneKey(ctx context.Context, sid, pid string, k pane.KeyEvent) error {
	if !c.stuck {
		switch k.Code {
		case "down":
			c.at = min(c.at+1, 1)
		case "up":
			c.at = max(c.at-1, 0)
		}
		c.redraw()
	}
	return c.screenConn.SendPaneKey(ctx, sid, pid, k)
}

func (c *trustConn) FetchSnapshot(ctx context.Context, req daemon.SnapshotFetchRequest) (daemon.SnapshotFetchResponse, error) {
	b, err := pane.EncodeSnapshot(c.snap)
	return daemon.SnapshotFetchResponse{Encoded: b}, err
}

func keyCodes(ks []pane.KeyEvent) []string {
	out := make([]string, 0, len(ks))
	for _, k := range ks {
		if k.Code != "" {
			out = append(out, k.Code)
		} else {
			out = append(out, k.Text)
		}
	}
	return out
}

// Issue #37: the folder-trust dialog is answered by naming the option. The
// cursor is moved, seen on the option, and only then is enter pressed.
func TestChooseAnswersTheTrustDialogByLabel(t *testing.T) {
	c := newTrustConn(t)
	api := &API{Conn: c}
	res, err := api.Choose(context.Background(), "pt-new", "Yes, I trust this folder", SendOptions{})
	if err != nil {
		t.Fatalf("Choose: %v", err)
	}
	if got := keyCodes(c.keys); !reflect.DeepEqual(got, []string{"down", "enter"}) {
		t.Fatalf("keys = %v, want down then enter", got)
	}
	if !res.Answered || !reflect.DeepEqual(res.Keys, []string{"down", "enter"}) || len(c.pastes) != 0 {
		t.Fatalf("res = %+v, pastes %q", res, c.pastes)
	}
}

func TestChooseTheCursorsOwnOptionPressesOnlyEnter(t *testing.T) {
	c := newTrustConn(t)
	if _, err := (&API{Conn: c}).Choose(context.Background(), "pt-new", "no, exit", SendOptions{}); err != nil {
		t.Fatalf("Choose: %v", err)
	}
	if got := keyCodes(c.keys); !reflect.DeepEqual(got, []string{"enter"}) {
		t.Fatalf("keys = %v, want enter alone", got)
	}
}

// Nothing is answered unless the caller names an option the menu has, whole.
func TestChooseRefusesWhatTheMenuDoesNotOffer(t *testing.T) {
	for _, label := range []string{"Yes", "2", "trust", "Yes, I trust this folder please"} {
		c := newTrustConn(t)
		_, err := (&API{Conn: c}).Choose(context.Background(), "pt-new", label, SendOptions{})
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("Choose(%q): err = %v, want ErrRefused", label, err)
		}
		if len(c.keys) != 0 || len(c.pastes) != 0 {
			t.Fatalf("Choose(%q) typed: %v %q", label, c.keys, c.pastes)
		}
	}
	if _, err := (&API{Conn: newTrustConn(t)}).Choose(context.Background(), "pt-new", " ", SendOptions{}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("empty label: err = %v, want ErrBadInput", err)
	}
}

// A cursor that is not seen to arrive is never confirmed.
func TestChooseNeverPressesEnterOnAnUnseenCursor(t *testing.T) {
	c := newTrustConn(t)
	c.stuck = true
	start := time.Now()
	_, err := (&API{Conn: c}).Choose(context.Background(), "pt-new", "Yes, I trust this folder", SendOptions{})
	if err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "enter was NOT pressed") {
		t.Fatalf("err = %v, want a failure that says enter was not pressed", err)
	}
	if got := keyCodes(c.keys); !reflect.DeepEqual(got, []string{"down"}) {
		t.Fatalf("keys = %v, want the arrow alone", got)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
}

// An agent at rest has no menu to answer.
func TestChooseRefusesAnAgentAtRest(t *testing.T) {
	api, c := claudeAPI(claudeIdleWith("", pane.Style{}))
	if _, err := api.Choose(context.Background(), "pt-alpha", "Yes", SendOptions{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want ErrRefused", err)
	}
	if len(c.keys) != 0 || len(c.pastes) != 0 {
		t.Fatalf("typed: %v %q", c.keys, c.pastes)
	}
}

// On a numbered menu the label picks the number, and its key is pressed.
func TestChooseOnANumberedMenuPressesTheDigit(t *testing.T) {
	api, c := claudeAPI(claudeApproval())
	res, err := api.Choose(context.Background(), "pt-alpha", "no", SendOptions{})
	if err != nil {
		t.Fatalf("Choose: %v", err)
	}
	if got := keyCodes(c.keys); !reflect.DeepEqual(got, []string{"3"}) || !res.Answered {
		t.Fatalf("keys = %v res = %+v, want the key 3", got, res)
	}
}
