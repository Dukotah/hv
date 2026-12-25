package roster

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInspectCountsTheLostListAndCreatesNothing(t *testing.T) {
	base := t.TempDir()
	d := filepath.Join(base, "not-yet")
	t.Setenv(DirEnv, d)
	t.Setenv("HV_INSTANCE", "")

	for _, running := range []bool{true, false} {
		n, live, file, err := Inspect(running)
		if err != nil || n != 0 || live {
			t.Fatalf("no file (daemon running %v): %d, %v, %v; want 0, false, nil", running, n, live, err)
		}
		if file != filepath.Join(d, "roster-lost.json") {
			t.Errorf("file = %s", file)
		}
	}
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Fatalf("Inspect created the roster directory: %v", err)
	}

	if err := write("roster-lost", []Entry{{Name: "a", Dir: "/x"}, {Name: "b", Dir: "/y"}}); err != nil {
		t.Fatal(err)
	}
	if n, live, _, err := Inspect(true); err != nil || n != 2 || live {
		t.Fatalf("two lost agents: %d, %v, %v", n, live, err)
	}

	if err := os.WriteFile(filepath.Join(d, "roster-lost.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Inspect(true); err == nil {
		t.Fatal("a broken lost list must be reported, not read as empty")
	}
}

// TestInspectCountsTheLiveRosterWithNoDaemon is #107. After `hv kill-daemon
// -f` the agents are still in the live roster; the next daemon start moves
// them to the lost list in place of what was there, and `hv restore` brings
// them back. With no daemon running they are what restore would use.
func TestInspectCountsTheLiveRosterWithNoDaemon(t *testing.T) {
	d := t.TempDir()
	t.Setenv(DirEnv, d)
	t.Setenv("HV_INSTANCE", "")
	if err := write("roster-lost", []Entry{{Name: "old", Dir: "/o"}}); err != nil {
		t.Fatal(err)
	}
	if err := Save([]Entry{{Name: "a", Dir: "/x"}, {Name: "b", Dir: "/y"}, {Name: "c", Dir: "/z"}}); err != nil {
		t.Fatal(err)
	}

	n, live, file, err := Inspect(false)
	if err != nil || n != 3 || !live || filepath.Base(file) != "roster.json" {
		t.Fatalf("no daemon: %d, %v, %s, %v; want 3 from roster.json", n, live, file, err)
	}
	// With a daemon running, the live roster is its own running agents.
	if n, live, _, err := Inspect(true); err != nil || n != 1 || live {
		t.Fatalf("daemon running: %d, %v, %v; want the 1 lost agent", n, live, err)
	}
	// What Inspect counted is what restore gets once a daemon starts.
	if moved, err := Rotate(); err != nil || moved != 3 || len(Lost()) != 3 {
		t.Fatalf("Rotate moved %d (%v), lost list %d; want 3", moved, err, len(Lost()))
	}

	// An empty live roster leaves the lost list as the answer.
	if n, live, _, err := Inspect(false); err != nil || n != 3 || live {
		t.Fatalf("after rotate: %d, %v, %v; want the 3 lost agents", n, live, err)
	}
}

func TestInspectHonoursTheInstance(t *testing.T) {
	d := t.TempDir()
	t.Setenv(DirEnv, d)
	t.Setenv("HV_INSTANCE", "doctor-test")
	_, _, file, _ := Inspect(true)
	if filepath.Base(file) != "roster-lost-doctor-test.json" {
		t.Fatalf("file = %s, want the instance's own", file)
	}
	if err := Save([]Entry{{Name: "a", Dir: "/x"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, file, _ := Inspect(false); filepath.Base(file) != "roster-doctor-test.json" {
		t.Fatalf("file = %s, want the instance's own live roster", file)
	}
}
