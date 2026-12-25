package roster

import (
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
)

// A session hv up started keeps its origin through the roster, one pane or
// several, so after `hv restart` it is still the file's and `hv down` still
// finds it.
func TestTheRosterCarriesASessionsOrigin(t *testing.T) {
	list := FromDaemon([]daemon.SessionInfo{
		{ID: "s1", Name: "one", Origin: "up:/w/hv.json", Panes: []daemon.PaneInfo{{ID: "p1", CWD: "/w", Command: []string{"sleep", "1"}}}},
		{ID: "s2", Name: "two", Origin: "up:/w/hv.json", Panes: []daemon.PaneInfo{
			{ID: "p1", CWD: "/w", Command: []string{"sleep", "1"}},
			{ID: "p2", CWD: "/w", Command: []string{"sleep", "2"}},
		}},
		{ID: "s3", Name: "mine", Panes: []daemon.PaneInfo{{ID: "p1", CWD: "/w", Command: []string{"sleep", "1"}}}},
	})
	want := map[string]string{"one": "up:/w/hv.json", "two": "up:/w/hv.json", "mine": ""}
	if len(list) != 3 {
		t.Fatalf("%d entries", len(list))
	}
	for _, e := range list {
		if e.Origin != want[e.Name] {
			t.Errorf("%s: origin %q, want %q", e.Name, e.Origin, want[e.Name])
		}
	}
}
