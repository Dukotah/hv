package fleet

import (
	"strings"
	"testing"
	"time"
)

// TestQualifyPIDsSamePIDDifferentStart is the pid-reuse guarantee: one number,
// two processes, two identities.
func TestQualifyPIDsSamePIDDifferentStart(t *testing.T) {
	t1 := time.Unix(1_700_000_000, 0)
	t2 := t1.Add(3 * time.Hour)
	a := QualifyPIDs([]Session{{ID: "pid:4242", PID: 4242, ProcStart: t1}})[0]
	b := QualifyPIDs([]Session{{ID: "pid:4242", PID: 4242, ProcStart: t2}})[0]
	if a.ID == b.ID {
		t.Fatalf("a reused pid kept the identity: both are %q", a.ID)
	}
	for _, s := range []Session{a, b} {
		if !strings.HasPrefix(s.ID, "pid:4242@") {
			t.Errorf("ID = %q, want pid:4242@<start>", s.ID)
		}
		if pid, q, ok := ParsePIDID(s.ID); !ok || pid != 4242 || q == "" {
			t.Errorf("ParsePIDID(%q) = %d, %q, %v", s.ID, pid, q, ok)
		}
	}
	// The same process is the same ID on every scan.
	again := QualifyPIDs([]Session{{ID: "pid:4242", PID: 4242, ProcStart: t1}})[0]
	if again.ID != a.ID {
		t.Fatalf("one process, two IDs across scans: %q then %q", a.ID, again.ID)
	}
}

func TestQualifyPIDsLeavesEverythingElse(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	in := []Session{
		{ID: "3a5c638e", PID: 10, ProcStart: start},           // a daemon short id
		{ID: "hook:uuid-1", PID: 11, ProcStart: start},        // a hook row
		{ID: "pid:12", PID: 12},                               // start unknown: bare
		{ID: "pid:13", PID: 99, ProcStart: start},             // id does not name its pid
		{ID: "pid:14@already", PID: 14, ProcStart: start},     // already qualified
		{ID: "pid:15", PID: 0, ProcStart: start},              // no pid
		{ID: "session-name", PID: 16, ProcStart: time.Time{}}, // nothing to do
	}
	want := []string{"3a5c638e", "hook:uuid-1", "pid:12", "pid:13", "pid:14@already", "pid:15", "session-name"}
	got := QualifyPIDs(append([]Session(nil), in...))
	for i := range want {
		if got[i].ID != want[i] {
			t.Errorf("QualifyPIDs changed %q to %q", want[i], got[i].ID)
		}
	}
}

// TestQualifyAfterMergeKeepsJoins: qualification runs after Merge, so the
// daemon listing's "pid:9" and the process scan's "pid:9" still join into one
// row, and that row is the one that gets qualified.
func TestQualifyAfterMergeKeepsJoins(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	listing := []Session{{ID: "pid:9", Kind: KindInteractive, PID: 9, State: StateIdle, StateReason: ClaudeReason}}
	procs := []Session{{ID: "pid:9", PID: 9, ProcStart: start, Harness: "claude-code", State: StateNeedsInput, StateReason: "harness rule 2"}}
	hooks := []Session{{ID: "hook:u", SessionID: "u", PID: 9, State: StateNeedsInput, StateReason: "hook"}}
	merged := QualifyPIDs(MergeAll(listing, procs, hooks))
	if len(merged) != 1 {
		t.Fatalf("merged into %d rows, want 1: %+v", len(merged), merged)
	}
	if merged[0].ProcStart != start || !strings.HasPrefix(merged[0].ID, "pid:9@") {
		t.Fatalf("merged row = %+v", merged[0])
	}
}

func TestMergeDropsProcStartWhenThePIDChanges(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	got := Merge(
		[]Session{{ID: "x", PID: 1, ProcStart: start}},
		[]Session{{ID: "x", PID: 2}},
	)
	if len(got) != 1 || got[0].PID != 2 || !got[0].ProcStart.IsZero() {
		t.Fatalf("Merge = %+v; a start time must not follow a different pid", got)
	}
}

func TestParsePIDID(t *testing.T) {
	tests := []struct {
		id   string
		pid  int
		q    string
		okay bool
	}{
		{"pid:1234", 1234, "", true},
		{"pid:1234@lq2x9k0", 1234, "lq2x9k0", true},
		{" pid:7 ", 7, "", true},
		{"pid:", 0, "", false},
		{"pid:-1", 0, "", false},
		{"pid:abc", 0, "", false},
		{"3a5c638e", 0, "", false},
		{"hook:pid:1", 0, "", false},
	}
	for _, tc := range tests {
		pid, q, ok := ParsePIDID(tc.id)
		if pid != tc.pid || q != tc.q || ok != tc.okay {
			t.Errorf("ParsePIDID(%q) = %d, %q, %v; want %d, %q, %v", tc.id, pid, q, ok, tc.pid, tc.q, tc.okay)
		}
	}
}
