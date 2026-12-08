package fleet

import (
	"testing"
	"time"
)

func TestMerge(t *testing.T) {
	t0 := time.UnixMilli(1796070528970)
	t1 := t0.Add(time.Minute)

	tests := []struct {
		name  string
		prior []Session
		next  []Session
		want  []Session
	}{{
		name:  "a harness state beats the daemon's coarse idle",
		prior: []Session{{ID: "pid:9", Kind: KindInteractive, Name: "dev-9", State: StateIdle, StateReason: ClaudeReason}},
		next:  []Session{{ID: "pid:9", State: StateNeedsInput, StateReason: "harness claude-code rule 2 reports needs_input", Harness: "claude-code"}},
		want: []Session{{
			ID: "pid:9", Kind: KindInteractive, Name: "dev-9",
			State: StateNeedsInput, StateReason: "harness claude-code rule 2 reports needs_input",
			Harness: "claude-code",
		}},
	}, {
		name:  "daemon-only fields survive a harness scan that knows none of them",
		prior: []Session{{ID: "3a5c638e", SessionID: "uuid", Name: "nightly", Kind: KindBackground, Attachable: true, State: StateIdle, StateReason: ClaudeReason, StartedAt: t0}},
		next:  []Session{{ID: "3a5c638e", State: StateWorking, StateReason: "harness", Harness: "claude-code", PID: 400}},
		want: []Session{{
			ID: "3a5c638e", SessionID: "uuid", Name: "nightly", Kind: KindBackground, Attachable: true,
			PID: 400, State: StateWorking, StateReason: "harness", Harness: "claude-code", StartedAt: t0,
		}},
	}, {
		name:  "an unknown state never overwrites a real one",
		prior: []Session{{ID: "pid:9", State: StateNeedsInput, StateReason: "harness rule 2"}},
		next:  []Session{{ID: "pid:9", State: StateUnknown, StateReason: "no screen to read"}},
		want:  []Session{{ID: "pid:9", State: StateNeedsInput, StateReason: "harness rule 2"}},
	}, {
		name:  "an unknown prior keeps the later reason when the later is also unknown",
		prior: []Session{{ID: "pid:9", State: StateUnknown}},
		next:  []Session{{ID: "pid:9", State: StateUnknown, StateReason: "no screen to read"}},
		want:  []Session{{ID: "pid:9", State: StateUnknown, StateReason: "no screen to read"}},
	}, {
		name:  "emptiness never blanks a field",
		prior: []Session{{ID: "pid:9", SessionID: "uuid", Name: "dev-9", CWD: "/w", Harness: "claude-code", TmuxTarget: "main:0.1", Kind: KindInteractive, PID: 9, StartedAt: t0, State: StateIdle, StateReason: "r"}},
		next:  []Session{{ID: "pid:9"}},
		want:  []Session{{ID: "pid:9", SessionID: "uuid", Name: "dev-9", CWD: "/w", Harness: "claude-code", TmuxTarget: "main:0.1", Kind: KindInteractive, PID: 9, StartedAt: t0, State: StateIdle, StateReason: "r"}},
	}, {
		name:  "Attachable only ever goes false to true",
		prior: []Session{{ID: "a", Attachable: true}, {ID: "b"}},
		next:  []Session{{ID: "a"}, {ID: "b", Attachable: true}},
		want:  []Session{{ID: "a", Attachable: true, State: StateUnknown}, {ID: "b", Attachable: true, State: StateUnknown}},
	}, {
		name:  "Kind is decided by whoever knew first",
		prior: []Session{{ID: "a", Kind: KindBackground}},
		next:  []Session{{ID: "a", Kind: KindInteractive}},
		want:  []Session{{ID: "a", Kind: KindBackground, State: StateUnknown}},
	}, {
		name:  "a session only the later source found is appended",
		prior: []Session{{ID: "pid:1", State: StateIdle}},
		next:  []Session{{ID: "pid:2", State: StateWorking, Harness: "codex"}},
		want:  []Session{{ID: "pid:1", State: StateIdle}, {ID: "pid:2", State: StateWorking, Harness: "codex"}},
	}, {
		name:  "a PID match reconciles the daemon's id with a process scan's",
		prior: []Session{{ID: "3a5c638e", Kind: KindBackground, Attachable: true, PID: 1234, State: StateIdle, StateReason: ClaudeReason}},
		next:  []Session{{ID: "pid:1234", PID: 1234, Harness: "claude-code", State: StateNeedsInput, StateReason: "harness rule 2"}},
		want: []Session{{
			ID: "3a5c638e", Kind: KindBackground, Attachable: true, PID: 1234,
			Harness: "claude-code", State: StateNeedsInput, StateReason: "harness rule 2",
		}},
	}, {
		name:  "LastChange only moves forward",
		prior: []Session{{ID: "a", LastChange: t1}},
		next:  []Session{{ID: "a", LastChange: t0}},
		want:  []Session{{ID: "a", LastChange: t1, State: StateUnknown}},
	}, {
		name:  "a session with no id cannot be merged or acted on, so it is dropped",
		prior: []Session{{ID: "a"}},
		next:  []Session{{Name: "ghost"}},
		want:  []Session{{ID: "a"}}, // untouched: no enrichment ran at all
	}, {
		name:  "an empty prior is just the later source",
		prior: nil,
		next:  []Session{{ID: "a", State: StateWorking}},
		want:  []Session{{ID: "a", State: StateWorking}},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EnrichMerger{}.Merge(tt.prior, tt.next)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d sessions, want %d: %+v", len(got), len(tt.want), got)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("session %d:\n got %+v\nwant %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestMergeDoesNotMutatePrior(t *testing.T) {
	prior := []Session{{ID: "a", State: StateIdle, StateReason: ClaudeReason}}
	Merge(prior, []Session{{ID: "a", State: StateNeedsInput, StateReason: "harness"}})
	if prior[0].State != StateIdle {
		t.Fatalf("Merge mutated its input: %+v", prior[0])
	}
}

func TestMergeAll(t *testing.T) {
	daemon := []Session{
		{ID: "pid:9", Kind: KindInteractive, Name: "dev-9", State: StateIdle, StateReason: ClaudeReason, PID: 9},
		{ID: "pid:10", Kind: KindInteractive, Name: "dev-10", State: StateWorking, StateReason: ClaudeReason, PID: 10},
	}
	harnessScan := []Session{
		{ID: "pid:9", PID: 9, Harness: "claude-code", State: StateNeedsInput, StateReason: "harness rule 2"},
		{ID: "pid:10", PID: 10, Harness: "claude-code", State: StateUnknown, StateReason: "no screen"},
	}
	tmuxScan := []Session{{ID: "pid:9", PID: 9, TmuxTarget: "main:0.1"}}

	got := MergeAll(daemon, harnessScan, tmuxScan)
	if len(got) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(got), got)
	}
	if got[0].State != StateNeedsInput || !got[0].InInbox() {
		t.Errorf("the harness state should have won: %+v", got[0])
	}
	if got[0].TmuxTarget != "main:0.1" || got[0].Name != "dev-9" || got[0].Kind != KindInteractive {
		t.Errorf("enrichment lost a field: %+v", got[0])
	}
	if got[1].State != StateWorking || got[1].StateReason != ClaudeReason {
		t.Errorf("an unknown harness verdict blanked the daemon's: %+v", got[1])
	}
	if got[1].Harness != "claude-code" {
		t.Errorf("Harness should still be carried through on an unknown state: %+v", got[1])
	}
}

// TestMergeJoinsOnSessionID: the conversation UUID is globally unique, so it is
// proof of identity and the key that lets a source which knows the agent's own
// session id reach a session the daemon named differently.
func TestMergeJoinsOnSessionID(t *testing.T) {
	prior := []Session{{
		ID: "3a5c638e", SessionID: "d2992134-b7f1-4bc9-bcda-c57f81239161",
		Kind: KindBackground, Attachable: true, Name: "nightly",
		State: StateIdle, StateReason: ClaudeReason,
	}}
	next := []Session{{
		ID: "pid:1234", PID: 1234, SessionID: "d2992134-b7f1-4bc9-bcda-c57f81239161",
		Harness: "claude-code", State: StateNeedsInput, StateReason: "harness rule 2",
	}}
	got := Merge(prior, next)
	if len(got) != 1 {
		t.Fatalf("a session matched by UUID must enrich, not duplicate: %+v", got)
	}
	want := Session{
		ID: "3a5c638e", SessionID: "d2992134-b7f1-4bc9-bcda-c57f81239161",
		Kind: KindBackground, Attachable: true, Name: "nightly", PID: 1234,
		Harness: "claude-code", State: StateNeedsInput, StateReason: "harness rule 2",
	}
	if got[0] != want {
		t.Errorf("\n got %+v\nwant %+v", got[0], want)
	}
}

// TestMergeDoesNotJoinOnCWD guards the decision in EnrichMerger's doc: on a
// real machine every session can share one working directory, so a CWD join
// would attribute one agent's state to another. Two sessions, same CWD, no
// shared key: they must stay two.
func TestMergeDoesNotJoinOnCWD(t *testing.T) {
	prior := []Session{{ID: "3a5c638e", CWD: "/mnt/c/Users/me", Kind: KindBackground, State: StateIdle}}
	next := []Session{{ID: "pid:922", PID: 922, CWD: "/mnt/c/Users/me", State: StateNeedsInput, StateReason: "harness rule 2"}}
	got := Merge(prior, next)
	if len(got) != 2 {
		t.Fatalf("a shared CWD is not identity, got %d rows: %+v", len(got), got)
	}
	if got[0].State != StateIdle {
		t.Errorf("the background session took another agent's state: %+v", got[0])
	}
}

// TestMergeIndexesAKeyLearnedFromEnrichment: source 2 teaches the row its PID,
// source 3 knows the session only by that PID. It must land on the same row.
func TestMergeIndexesAKeyLearnedFromEnrichment(t *testing.T) {
	daemon := []Session{{ID: "3a5c638e", SessionID: "uuid-1", Kind: KindBackground, Attachable: true, State: StateIdle, StateReason: ClaudeReason}}
	harnessScan := []Session{{ID: "pid:77", PID: 77, SessionID: "uuid-1", Harness: "claude-code", State: StateNeedsInput, StateReason: "harness rule 2"}}
	tmuxScan := []Session{{ID: "pid:77", PID: 77, TmuxTarget: "main:0.1"}}

	got := MergeAll(daemon, harnessScan, tmuxScan)
	if len(got) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(got), got)
	}
	if got[0].TmuxTarget != "main:0.1" {
		t.Errorf("the third source could not find the row it enriched: %+v", got[0])
	}
	if got[0].ID != "3a5c638e" {
		t.Errorf("ID must stay the one Phase 4 hangs ack/snooze off: %+v", got[0])
	}
}
