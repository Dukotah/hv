package roster

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
)

// TestTheRosterKeepsEachAgentsSize: an agent created at 110x32 came back from
// `hv restart` at the daemon's 80-column default, found playtesting (#38). The
// size has to survive the whole trip: read from the pane, saved, moved aside as
// lost by the next daemon, and read back.
func TestTheRosterKeepsEachAgentsSize(t *testing.T) {
	t.Setenv(DirEnv, t.TempDir())
	fromClient := FromDaemon([]daemon.SessionInfo{{ID: "s1", Name: "api", Panes: []daemon.PaneInfo{
		{ID: "p1", Command: []string{"claude"}, CWD: "/src/api", Cols: 110, Rows: 32},
	}}})
	fromDaemon := FromSessions([]session.Info{{ID: "s1", Name: "api", Panes: []session.PaneInfo{
		{ID: "p1", Command: []string{"claude"}, Dir: "/src/api", Cols: 110, Rows: 32},
	}}})
	want := []Entry{{Name: "api", Dir: "/src/api", Command: []string{"claude"}, Cols: 110, Rows: 32}}
	if !reflect.DeepEqual(fromClient, want) || !reflect.DeepEqual(fromDaemon, want) {
		t.Fatalf("FromDaemon = %+v, FromSessions = %+v, want %+v", fromClient, fromDaemon, want)
	}
	if err := Save(fromClient); err != nil {
		t.Fatal(err)
	}
	if _, err := Rotate(); err != nil {
		t.Fatal(err)
	}
	lost := Lost()
	if len(lost) != 1 {
		t.Fatalf("Lost = %+v", lost)
	}
	if c, r := lost[0].Size(80, 24); c != 110 || r != 32 {
		t.Fatalf("a restored agent would start at %dx%d, want the 110x32 it had", c, r)
	}
}

// TestARosterWithoutSizesStillLoads: a roster written before sizes were kept
// must load, and its agents start at whatever size restore would have used
// before, including zero, which the daemon reads as its default.
func TestARosterWithoutSizesStillLoads(t *testing.T) {
	d := t.TempDir()
	t.Setenv(DirEnv, d)
	t.Setenv(daemon.InstanceEnv, "")
	old := `{
  "saved": "2026-06-01T10:00:00Z",
  "agents": [
    {"name": "api", "dir": "/src/api", "command": ["claude"], "session_id": "abc", "pid": 42, "started": 7}
  ]
}`
	if err := os.WriteFile(filepath.Join(d, "roster-lost.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []Entry{{Name: "api", Dir: "/src/api", Command: []string{"claude"}, SessionID: "abc", PID: 42, Started: 7}}
	got := Lost()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Lost = %+v, want %+v", got, want)
	}
	if c, r := got[0].Size(100, 30); c != 100 || r != 30 {
		t.Fatalf("Size(100, 30) = %dx%d for an entry with no size, want 100x30", c, r)
	}
	if c, r := got[0].Size(0, 0); c != 0 || r != 0 {
		t.Fatalf("Size(0, 0) = %dx%d for an entry with no size, want 0x0", c, r)
	}
}

// TestAHalfKnownSizeIsNotUsed: one dimension without the other is not a size
// an agent ever had.
func TestAHalfKnownSizeIsNotUsed(t *testing.T) {
	for _, e := range []Entry{{Cols: 110}, {Rows: 32}} {
		if c, r := e.Size(100, 30); c != 100 || r != 30 {
			t.Errorf("%+v: Size(100, 30) = %dx%d, want 100x30", e, c, r)
		}
	}
}
