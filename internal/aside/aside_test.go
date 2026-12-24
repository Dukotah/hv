package aside

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
)

var t0 = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aside.json")
	got, err := Load(path)
	if err != nil || len(got) != 0 {
		t.Fatalf("Load of a missing file = %v, %v; want no marks and no error", got, err)
	}
	s := fleet.Session{ID: "a", State: fleet.StateNeedsInput, LastChange: t0.Add(-time.Minute)}
	ack, _ := rank.NewAside(s, rank.AsideAck, 0, t0)
	s.ID = "b"
	snz, _ := rank.NewAside(s, rank.AsideSnooze, time.Hour, t0)
	snz.Session, snz.PID = "sess-1", 77
	if err := Save(path, Marks{"a": ack, "b": snz}, t0); err != nil {
		t.Fatal(err)
	}
	got, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["b"].Session != "sess-1" || got["b"].PID != 77 || !got["b"].Until.Equal(snz.Until) || got["a"].Kind != rank.AsideAck {
		t.Fatalf("round trip = %+v", got)
	}

	// An expired snooze is not written back, and nothing left removes the file.
	if err := Update(path, t0.Add(2*time.Hour), func(m Marks) bool { return m.Forget("a") }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still there with no live marks: %v", err)
	}
}

func TestABrokenFileIsReportedAndReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aside.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := Load(path); err == nil || len(m) != 0 {
		t.Fatalf("Load of a broken file = %v, %v; want an error and no marks", m, err)
	}
	s := fleet.Session{ID: "a", State: fleet.StateIdle}
	a, _ := rank.NewAside(s, rank.AsideAck, 0, t0)
	if err := Update(path, t0, func(m Marks) bool { m["a"] = a; return true }); err != nil {
		t.Fatal(err)
	}
	if m, err := Load(path); err != nil || len(m) != 1 {
		t.Fatalf("after Update: %v, %v", m, err)
	}
}

func TestPathIsPerInstance(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DirEnv, dir)
	t.Setenv(instanceEnv, "")
	if got := Path(); got != filepath.Join(dir, "aside.json") {
		t.Fatalf("Path() = %q", got)
	}
	t.Setenv(instanceEnv, "dev")
	if got := Path(); !strings.HasSuffix(got, "aside-dev.json") {
		t.Fatalf("Path() under HV_INSTANCE=dev = %q", got)
	}
}
