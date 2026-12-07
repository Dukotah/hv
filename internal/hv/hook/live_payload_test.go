package hook

import (
	"context"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/fleet"
)

// The payloads below are VERBATIM captures from Claude Code 2.1.325, taken by
// installing hv's own generated settings.json (Installer, DefaultEvents) into
// a throwaway project with --settings, pointing the entries at a capture
// script, and running one `claude -p` turn. Nothing about them is invented:
// they are what Claude Code wrote to the hook's stdin, with the transcript
// paths and ids left as they came.
//
// What that run established, which no unit test can:
//
//   - Claude Code ACCEPTS hv's generated document — the exec form (`args`),
//     `async: true`, `timeout`, and the `{matcher, hooks}` group — and loads
//     the hooks rather than reporting an invalid entry.
//   - It spawns the entry with exactly the argv the installer wrote, in order:
//     `agent-hook --marker=hv-agent-hook/v1 --state-dir=<dir> claude-code
//     <Event>`. That is what makes the flags-before-positionals parse in
//     cmd/hv correct.
//   - SessionStart, UserPromptSubmit, Stop and SessionEnd all fired for one
//     non-interactive turn, each carrying the same session_id.
//
// Keeping the raw bytes here is the point: if a future Claude Code renames a
// field hv reads, this test fails instead of the Inbox quietly going blank.
const (
	liveSession = "cf334e8c-269a-49c6-ab81-34f7a7d5c80a"
	liveCWD     = "/tmp/claude-1000/-mnt-c-Users-me/cddabb01-f33e-495a-bd84-08d42595723d/scratchpad/hooklive/proj"

	liveSessionStart = `{"session_id":"cf334e8c-269a-49c6-ab81-34f7a7d5c80a","transcript_path":"/home/u/.claude/projects/p/cf334e8c.jsonl","cwd":"` + liveCWD + `","hook_event_name":"SessionStart","source":"startup"}`

	liveUserPromptSubmit = `{"session_id":"cf334e8c-269a-49c6-ab81-34f7a7d5c80a","transcript_path":"/home/u/.claude/projects/p/cf334e8c.jsonl","cwd":"` + liveCWD + `","prompt_id":"29cc1b6a-bca1-444d-a1f5-516ceadc4842","permission_mode":"default","hook_event_name":"UserPromptSubmit","prompt":"Reply with exactly: ok"}`

	// Note effort, background_tasks and session_crons: fields hv does not
	// read, present in the real payload. The parse must ignore them.
	liveStop = `{"session_id":"cf334e8c-269a-49c6-ab81-34f7a7d5c80a","transcript_path":"/home/u/.claude/projects/p/cf334e8c.jsonl","cwd":"` + liveCWD + `","prompt_id":"29cc1b6a-bca1-444d-a1f5-516ceadc4842","permission_mode":"default","effort":{"level":"medium"},"hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"ok","background_tasks":[],"session_crons":[]}`

	liveSessionEnd = `{"session_id":"cf334e8c-269a-49c6-ab81-34f7a7d5c80a","transcript_path":"/home/u/.claude/projects/p/cf334e8c.jsonl","cwd":"` + liveCWD + `","prompt_id":"29cc1b6a-bca1-444d-a1f5-516ceadc4842","hook_event_name":"SessionEnd","reason":"other"}`
)

// TestLivePayloadsClassify runs each captured payload through the real path —
// Handle writes, Store reads — and checks the state hv derives from it.
func TestLivePayloadsClassify(t *testing.T) {
	tests := []struct {
		event   string
		payload string
		state   fleet.State
		ended   bool
	}{
		// SessionStart says the session is up, not what it is doing. unknown
		// is the honest answer and fleet.Merge treats it as no information.
		{EventSessionStart, liveSessionStart, fleet.StateUnknown, false},
		{EventUserPromptSubmit, liveUserPromptSubmit, fleet.StateWorking, false},
		{EventStop, liveStop, fleet.StateIdle, false},
		{EventSessionEnd, liveSessionEnd, fleet.StateDone, true},
	}
	for _, tc := range tests {
		t.Run(tc.event, func(t *testing.T) {
			dir := t.TempDir()
			// The event arrives BOTH ways in the real world: as the argv
			// positional the installer pinned, and as hook_event_name in the
			// payload. Both must give the same answer.
			for _, argvEvent := range []string{tc.event, ""} {
				if err := Handle(HarnessClaudeCode, argvEvent, []byte(tc.payload), dir); err != nil {
					t.Fatalf("Handle(argv event %q): %v", argvEvent, err)
				}
				entries, err := (&Store{Dir: dir}).Load()
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				if len(entries) != 1 {
					t.Fatalf("got %d entries, want 1", len(entries))
				}
				e := entries[0]
				if e.SessionID != liveSession {
					t.Errorf("SessionID = %q, want %q", e.SessionID, liveSession)
				}
				if e.CWD != liveCWD {
					t.Errorf("CWD = %q, want the payload's cwd", e.CWD)
				}
				if e.Transcript == "" {
					t.Error("Transcript is empty; the payload carries transcript_path")
				}
				if e.Event != tc.event {
					t.Errorf("Event = %q, want %q", e.Event, tc.event)
				}
				if e.State != tc.state {
					t.Errorf("State = %q, want %q (reason %q)", e.State, tc.state, e.Reason)
				}
				if e.Ended != tc.ended {
					t.Errorf("Ended = %v, want %v", e.Ended, tc.ended)
				}
				if e.Reason == "" {
					t.Error("Reason is empty, and fleet's contract makes it mandatory")
				}
			}
		})
	}
}

// TestLiveTurnThroughTheSource replays the whole captured turn in order and
// checks what the fleet ends up believing at each step, joined to a
// daemon-listed session by its uuid.
func TestLiveTurnThroughTheSource(t *testing.T) {
	dir := t.TempDir()
	daemon := []fleet.Session{{
		ID: "2d3a7dbf", SessionID: liveSession, Kind: fleet.KindBackground,
		Attachable: true, State: fleet.StateIdle, StateReason: fleet.ClaudeReason,
	}}
	src := &Source{Dir: dir, Alive: func(Entry) bool { return true }}

	step := func(event, payload string) []fleet.Session {
		t.Helper()
		if err := Handle(HarnessClaudeCode, event, []byte(payload), dir); err != nil {
			t.Fatalf("%s: %v", event, err)
		}
		hookSessions, err := src.Scan(context.Background())
		if err != nil {
			t.Fatalf("%s: Scan: %v", event, err)
		}
		return fleet.MergeAll(daemon, hookSessions)
	}

	// SessionStart: one row, still the daemon's state (unknown never wins).
	merged := step(EventSessionStart, liveSessionStart)
	if len(merged) != 1 {
		t.Fatalf("SessionStart split the session into %d rows: %+v", len(merged), merged)
	}
	if merged[0].State != fleet.StateIdle {
		t.Errorf("after SessionStart State = %q; unknown must not overwrite", merged[0].State)
	}

	// UserPromptSubmit: hook state wins, and the row keeps the daemon's id
	// and attachability.
	merged = step(EventUserPromptSubmit, liveUserPromptSubmit)
	if len(merged) != 1 || merged[0].ID != "2d3a7dbf" || !merged[0].Attachable {
		t.Fatalf("the hook row did not join the daemon row: %+v", merged)
	}
	if merged[0].State != fleet.StateWorking {
		t.Errorf("after UserPromptSubmit State = %q, want working", merged[0].State)
	}

	merged = step(EventStop, liveStop)
	if merged[0].State != fleet.StateIdle {
		t.Errorf("after Stop State = %q, want idle", merged[0].State)
	}

	// SessionEnd is terminal: the Source stops reporting it entirely, so the
	// fleet falls back to whatever the daemon still says.
	merged = step(EventSessionEnd, liveSessionEnd)
	if len(merged) != 1 {
		t.Fatalf("SessionEnd left %d rows: %+v", len(merged), merged)
	}
	if merged[0].StateReason != fleet.ClaudeReason {
		t.Errorf("an ended session is still being reported by the hook source: %q", merged[0].StateReason)
	}

	// And Prune reclaims it.
	n, err := (&Store{Dir: dir}).Prune(24*time.Hour, func(Entry) bool { return true })
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if n != 1 {
		t.Errorf("Prune removed %d files, want the one ended session", n)
	}
}
