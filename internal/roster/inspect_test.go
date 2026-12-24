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

	n, file, err := Inspect()
	if err != nil || n != 0 {
		t.Fatalf("no file: %d, %v; want 0, nil", n, err)
	}
	if file != filepath.Join(d, "roster-lost.json") {
		t.Errorf("file = %s", file)
	}
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Fatalf("Inspect created the roster directory: %v", err)
	}

	if err := write("roster-lost", []Entry{{Name: "a", Dir: "/x"}, {Name: "b", Dir: "/y"}}); err != nil {
		t.Fatal(err)
	}
	if n, _, err := Inspect(); err != nil || n != 2 {
		t.Fatalf("two lost agents: %d, %v", n, err)
	}

	if err := os.WriteFile(file, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Inspect(); err == nil {
		t.Fatal("a broken lost list must be reported, not read as empty")
	}
}

func TestInspectHonoursTheInstance(t *testing.T) {
	d := t.TempDir()
	t.Setenv(DirEnv, d)
	t.Setenv("HV_INSTANCE", "doctor-test")
	_, file, _ := Inspect()
	if filepath.Base(file) != "roster-lost-doctor-test.json" {
		t.Fatalf("file = %s, want the instance's own", file)
	}
}
