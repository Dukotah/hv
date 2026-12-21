package awake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatePathHonoursInstance(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "cache"))

	t.Setenv(instanceEnv, "")
	base := StatePath()
	if filepath.Base(base) != "keep-awake.json" {
		t.Fatalf("default StatePath = %q, want keep-awake.json", base)
	}

	t.Setenv(instanceEnv, "test-inst")
	inst := StatePath()
	if filepath.Base(inst) != "keep-awake-test-inst.json" || inst == base {
		t.Fatalf("instance StatePath = %q, want distinct keep-awake-test-inst.json", inst)
	}
}

func TestManagerStateFileLifecycle(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	path := filepath.Join(t.TempDir(), "hv", "keep-awake.json")
	fake := NewFake()
	mgr := testManager(t, fake, &now, WithLinger(0), WithStateFile(path))

	// On start: state file exists with current pid and ModeOff.
	st, ok := ReadState(path)
	if !ok || st.Mode != ModeOff || st.Held || st.Line() != "keep-awake: off" {
		t.Fatalf("on start: st=%+v ok=%v", st, ok)
	}

	// Transition to ModeOn: held via fake.
	if err := mgr.SetMode(ModeOn); err != nil {
		t.Fatal(err)
	}
	st, ok = ReadState(path)
	if !ok || st.Mode != ModeOn || !st.Held || !st.Wanted || !strings.Contains(st.Line(), "held via fake") {
		t.Fatalf("after ModeOn: st=%+v ok=%v", st, ok)
	}

	// Transition to ModeAgents + Observe working agent, then idle.
	if err := mgr.SetMode(ModeAgents); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Observe(working("api")); err != nil {
		t.Fatal(err)
	}
	st, ok = ReadState(path)
	if !ok || st.Mode != ModeAgents || !st.Held || len(st.Working) != 1 || st.Working[0] != "api" {
		t.Fatalf("after Observe working: st=%+v ok=%v", st, ok)
	}
	if err := mgr.Observe(nil); err != nil {
		t.Fatal(err)
	}
	st, ok = ReadState(path)
	if !ok || st.Mode != ModeAgents || st.Held || st.Wanted || !strings.Contains(st.Line(), "idle") {
		t.Fatalf("after Observe idle: st=%+v ok=%v", st, ok)
	}

	// Lost hold detected on Observe updates the state file truthfully.
	fake.AcquireErr = &DegradedError{Mechanism: "fake", Limitation: "no helper", Fix: "set env"}
	_ = mgr.SetMode(ModeOn)
	st, ok = ReadState(path)
	if !ok || !st.Degraded || st.Held || !st.Wanted || !strings.Contains(st.Line(), "DEGRADED") {
		t.Fatalf("after degraded: st=%+v ok=%v", st, ok)
	}

	// Hold token released AFTER Close must not recreate the removed state file.
	fake.AcquireErr = nil
	rel, _ := mgr.Hold("manual")
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("state file still present after Close: %v", err)
	}
	rel()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("late Release recreated state file after Close: %v", err)
	}
}

func TestReadStateMissingStaleAndMalformed(t *testing.T) {
	dir := t.TempDir()

	// Missing file -> off.
	st, ok := readState(filepath.Join(dir, "missing.json"), func(int) bool { return true })
	if ok || st.Mode != ModeOff || st.Line() != "keep-awake: off" {
		t.Fatalf("missing file: st=%+v ok=%v", st, ok)
	}

	// Stale (dead) PID -> off, and reading does not delete the file.
	stalePath := filepath.Join(dir, "stale.json")
	if err := WriteState(stalePath, 424242, Status{Mode: ModeOn, Held: true, Wanted: true, Mechanism: "fake", Refs: 1}); err != nil {
		t.Fatal(err)
	}
	st, ok = readState(stalePath, func(pid int) bool { return pid != 424242 })
	if ok || st.Mode != ModeOff || st.Line() != "keep-awake: off" {
		t.Fatalf("stale pid: st=%+v ok=%v", st, ok)
	}
	if _, err := os.Stat(stalePath); err != nil {
		t.Fatalf("reading stale state must not remove it: %v", err)
	}

	// Malformed JSON, empty file, missing/invalid PID, and invalid mode -> off.
	for name, content := range map[string]string{
		"garbage":      "{not json",
		"empty":        "",
		"zero-pid":     `{"pid":0,"status":{"mode":"on","held":true}}`,
		"neg-pid":      `{"pid":-5,"status":{"mode":"on","held":true}}`,
		"missing-mode": `{"pid":123,"status":{"held":true}}`,
		"bad-mode":     `{"pid":123,"status":{"mode":"bogus","held":true}}`,
	} {
		p := filepath.Join(dir, name+".json")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		st, ok := readState(p, func(int) bool { return true })
		if ok || st.Mode != ModeOff || st.Line() != "keep-awake: off" {
			t.Errorf("%s: st=%+v ok=%v, want off/false", name, st, ok)
		}
	}
}

func TestCloseDoesNotDeleteAnotherOwnersState(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	path := filepath.Join(t.TempDir(), "hv", "keep-awake.json")

	ownerA := testManager(t, NewFake(), &now, WithStateFile(path), withStatePID(1001))
	if err := ownerA.SetMode(ModeOn); err != nil {
		t.Fatal(err)
	}

	// A second process overwrites the state file with its own PID.
	ownerB := testManager(t, NewFake(), &now, WithStateFile(path), withStatePID(2002))
	if err := ownerB.SetMode(ModeAgents); err != nil {
		t.Fatal(err)
	}

	// Owner A exiting must NOT delete owner B's live state.
	if err := ownerA.Close(); err != nil {
		t.Fatal(err)
	}
	st, ok := readState(path, func(pid int) bool { return pid == 2002 })
	if !ok || st.Mode != ModeAgents {
		t.Fatalf("owner A Close wiped owner B's state: st=%+v ok=%v", st, ok)
	}

	// Owner B exiting removes its own state file.
	if err := ownerB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("owner B's state file still present after owner B Close: %v", err)
	}
}
