package ui

import (
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/rank"
)

// TestExitedAgentRowSaysFinishedOrFailed: a dead pane is a fact, not an
// unread state, so its row is in "finished" — and the words tell a clean exit
// from a crash, since colour never carries a signal alone.
func TestExitedAgentRowSaysFinishedOrFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		err  string
		want string
	}{
		{"clean", 0, "", "ok, exit 0"},
		{"failed", 3, "exit status 3", "failed, exit 3"},
		{"signalled", -1, "signal: killed", "signal: killed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newFakeManager(t, 1, 80, 25)
			mgr.panes[0].Exited, mgr.panes[0].ExitCode, mgr.panes[0].ExitErr = true, tc.code, tc.err
			m := ownedConsole(t, mgr)
			items := m.visible()
			if len(items) != 1 {
				t.Fatalf("items = %+v", items)
			}
			if items[0].Bucket != rank.BucketDone || !strings.Contains(items[0].Why, tc.want) {
				t.Fatalf("row = %s %q, want finished bucket saying %q", items[0].Bucket, items[0].Why, tc.want)
			}
		})
	}
}
