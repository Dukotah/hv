package hook

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

var _ fleet.Source = (*Source)(nil)

const testSessionUUID = "11111111-2222-3333-4444-555555555555"

func seed(t *testing.T, dir string, entries ...Entry) {
	t.Helper()
	s := &Store{Dir: dir}
	for _, e := range entries {
		if err := s.Write(e); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSourceName(t *testing.T) {
	if got := (&Source{}).Name(); got != "hv-hooks" {
		t.Fatalf("Name = %q", got)
	}
}

func TestSourceScan(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0).UTC()
	seed(t, dir, Entry{
		SessionID:  testSessionUUID,
		CWD:        "/home/u/repo",
		PID:        4242,
		Harness:    HarnessClaudeCode,
		State:      fleet.StateNeedsInput,
		Reason:     "hook Notification(permission_prompt): the agent is asking permission to use a tool",
		Event:      EventNotification,
		PromptKind: "approval",
		At:         now.Add(-time.Minute),
	})

	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	got, err := src.Scan(context.Background())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Scan returned %d sessions, want 1", len(got))
	}
	s := got[0]
	if s.SessionID != testSessionUUID {
		t.Errorf("SessionID = %q, and it is the only key that joins to the daemon listing", s.SessionID)
	}
	if s.ID == "" {
		t.Error("ID is empty, so fleet.Merge would drop this session")
	}
	if s.State != fleet.StateNeedsInput {
		t.Errorf("State = %q", s.State)
	}
	if !strings.Contains(s.StateReason, "hook Notification") {
		t.Errorf("StateReason = %q; it must name the hook event", s.StateReason)
	}
	if s.PID != 4242 {
		t.Errorf("PID = %d", s.PID)
	}
	if s.CWD != "/home/u/repo" || s.Harness != HarnessClaudeCode {
		t.Errorf("session = %+v", s)
	}
	if !s.LastChange.Equal(now.Add(-time.Minute)) {
		t.Errorf("LastChange = %v", s.LastChange)
	}
	if !s.InInbox() {
		t.Error("a needs_input session is not in the Inbox")
	}
	// Decided-once fields stay unset, so a merge cannot lose them. See the
	// Session doc comment.
	if s.Kind != "" || s.Attachable || !s.StartedAt.IsZero() || s.Name != "" {
		t.Errorf("hook source claimed fields it cannot know: %+v", s)
	}
}

func TestSourceSkipsWhatCannotBeBelieved(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	fresh := now.Add(-time.Minute)

	tests := []struct {
		name  string
		entry Entry
		alive func(Entry) bool
		want  int
	}{
		{"live", Entry{SessionID: "a", State: fleet.StateNeedsInput, Reason: "r", Event: EventNotification, At: fresh}, func(Entry) bool { return true }, 1},
		{"ended", Entry{SessionID: "a", State: fleet.StateDone, Reason: "r", Event: EventSessionEnd, Ended: true, At: fresh}, func(Entry) bool { return true }, 0},
		{"stale", Entry{SessionID: "a", State: fleet.StateNeedsInput, Reason: "r", Event: EventNotification, At: now.Add(-24 * time.Hour)}, func(Entry) bool { return true }, 0},
		{"caller says gone", Entry{SessionID: "a", State: fleet.StateNeedsInput, Reason: "r", Event: EventNotification, At: fresh}, func(Entry) bool { return false }, 0},
		{"no alive hook, no pid recorded", Entry{SessionID: "a", State: fleet.StateIdle, Reason: "r", Event: EventStop, At: fresh}, nil, 1},
		{"no alive hook, pid gone", Entry{SessionID: "a", State: fleet.StateIdle, Reason: "r", Event: EventStop, PID: 999999, StartTicks: 7, At: fresh}, nil, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, tc.entry)
			src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: tc.alive}
			got, err := src.Scan(context.Background())
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("Scan returned %d sessions, want %d: %+v", len(got), tc.want, got)
			}
		})
	}
}

func TestSourceNegativeMaxAgeDisablesTheBound(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir, Entry{SessionID: "a", State: fleet.StateIdle, Reason: "r", Event: EventStop, At: now.Add(-10000 * time.Hour)})
	src := &Source{Dir: dir, MaxAge: -1, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	got, err := src.Scan(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("Scan = %d sessions, %v", len(got), err)
	}
}

// TestSourceReturnsWhatItParsedAlongsideAnError is fleet.Source's standing
// invariant: one broken source may never blank the fleet view.
func TestSourceReturnsWhatItParsedAlongsideAnError(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir, Entry{SessionID: "good", State: fleet.StateNeedsInput, Reason: "r", Event: EventNotification, At: now})
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	got, err := src.Scan(context.Background())
	if err == nil {
		t.Error("Scan: want the parse failure reported")
	}
	if len(got) != 1 || got[0].SessionID != "good" {
		t.Fatalf("Scan = %+v, want the good session despite the error", got)
	}
}

func TestSourceMissingDirIsSilence(t *testing.T) {
	src := &Source{Dir: filepath.Join(t.TempDir(), "never-installed")}
	got, err := src.Scan(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("Scan = %+v, %v; a machine with no hooks installed is silence, not a fault", got, err)
	}
}

func TestSourceHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&Source{Dir: t.TempDir()}).Scan(ctx); err == nil {
		t.Fatal("Scan on a cancelled context: want an error")
	}
}

// TestMergesAsTheLastSource is the point of the whole lane: hook state must
// win over the daemon listing's coarse status, without taking away the things
// only the listing knows.
func TestMergesAsTheLastSource(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir, Entry{
		SessionID: testSessionUUID,
		State:     fleet.StateNeedsInput,
		Reason:    "hook PermissionRequest: the agent is asking the human for permission to use Bash",
		Event:     EventPermissionRequest,
		At:        now,
	})
	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	hookSessions, err := src.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// What ClaudeSource reports for a background session: a short daemon id, no
	// pid, the conversation uuid, and the coarse "idle" that cannot tell
	// "finished" from "waiting on the human".
	daemon := []fleet.Session{{
		ID:          "2d3a7dbf",
		SessionID:   testSessionUUID,
		Name:        "lane-3a",
		CWD:         "/home/u/repo",
		Kind:        fleet.KindBackground,
		Attachable:  true,
		State:       fleet.StateIdle,
		StateReason: fleet.ClaudeReason,
		StartedAt:   now.Add(-time.Hour),
	}}

	merged := fleet.MergeAll(daemon, hookSessions)
	if len(merged) != 1 {
		t.Fatalf("merge produced %d sessions, want 1 — the join key did not match: %+v", len(merged), merged)
	}
	m := merged[0]
	if m.ID != "2d3a7dbf" {
		t.Errorf("ID = %q; merge must keep the first source's id so Phase 4's ack survives", m.ID)
	}
	if m.State != fleet.StateNeedsInput {
		t.Errorf("State = %q, want needs_input: hook state must outrank the daemon listing", m.State)
	}
	if !strings.Contains(m.StateReason, "hook PermissionRequest") {
		t.Errorf("StateReason = %q, want the hook's own explanation", m.StateReason)
	}
	if m.Kind != fleet.KindBackground || !m.Attachable {
		t.Errorf("the hook source took away what only the daemon knew: %+v", m)
	}
	if m.Name != "lane-3a" || m.CWD != "/home/u/repo" {
		t.Errorf("emptiness won over knowledge: %+v", m)
	}
	if !m.StartedAt.Equal(now.Add(-time.Hour)) {
		t.Errorf("StartedAt = %v", m.StartedAt)
	}
	if !m.LastChange.Equal(now) {
		t.Errorf("LastChange = %v, want the hook's timestamp", m.LastChange)
	}
	if !m.InInbox() {
		t.Error("the merged session is not in the Inbox, which is the whole point")
	}
}

// TestUnknownHookStateNeverOverwrites guards the conservative half: an event
// hv does not map must not empty a state another source got right.
func TestUnknownHookStateNeverOverwrites(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir, Entry{
		SessionID: testSessionUUID,
		State:     fleet.StateUnknown,
		Reason:    "hook SessionStart: the session started, which does not say whether it is working or waiting",
		Event:     EventSessionStart,
		At:        now,
	})
	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	hookSessions, _ := src.Scan(context.Background())
	daemon := []fleet.Session{{
		ID: "2d3a7dbf", SessionID: testSessionUUID, Kind: fleet.KindBackground,
		State: fleet.StateNeedsInput, StateReason: "the Claude Code daemon listing reports this session as waiting",
	}}
	merged := fleet.MergeAll(daemon, hookSessions)
	if len(merged) != 1 || merged[0].State != fleet.StateNeedsInput {
		t.Fatalf("an unknown hook state overwrote a real one: %+v", merged)
	}
}

// TestJoinsOnPIDWhenThereIsNoUUID covers the interactive case where some
// future source reports no uuid: the pid the hook found in its own ancestry is
// the fallback key, and "pid:<n>" is exactly what ClaudeSource names it.
func TestJoinsOnPIDWhenThereIsNoUUID(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir, Entry{
		SessionID: testSessionUUID, PID: 31337,
		State: fleet.StateNeedsInput, Reason: "hook Notification(permission_prompt): waiting", Event: EventNotification, At: now,
	})
	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	hookSessions, _ := src.Scan(context.Background())
	daemon := []fleet.Session{{
		ID: "pid:31337", PID: 31337, Kind: fleet.KindInteractive,
		State: fleet.StateIdle, StateReason: fleet.ClaudeReason,
	}}
	merged := fleet.MergeAll(daemon, hookSessions)
	if len(merged) != 1 {
		t.Fatalf("pid join failed: %+v", merged)
	}
	if merged[0].ID != "pid:31337" || merged[0].State != fleet.StateNeedsInput {
		t.Fatalf("merged = %+v", merged[0])
	}
}

// TestUnjoinedRowSurvivesAsItsOwnSession documents the known shape: a hook
// report for a session no other source lists still reaches the Inbox, under an
// id of its own.
func TestUnjoinedRowSurvivesAsItsOwnSession(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir, Entry{SessionID: "orphan-uuid", State: fleet.StateNeedsInput, Reason: "hook Elicitation: asking", Event: EventElicitation, At: now})
	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	hookSessions, _ := src.Scan(context.Background())
	merged := fleet.MergeAll(nil, hookSessions)
	if len(merged) != 1 || merged[0].ID != "hook:orphan-uuid" {
		t.Fatalf("merged = %+v", merged)
	}
}

func TestSessionAlwaysHasAReason(t *testing.T) {
	s := Entry{SessionID: "x", Event: EventStop}.Session()
	if s.State != fleet.StateUnknown {
		t.Errorf("State = %q, want unknown for an entry with none", s.State)
	}
	if s.StateReason == "" {
		t.Error("StateReason is empty, and fleet's contract makes it mandatory")
	}
}

// TestEndToEndHookToInbox runs the real path: a payload arrives, Handle writes
// it, Source reads it, Merge folds it, and rank puts it in the Inbox.
func TestEndToEndHookToInbox(t *testing.T) {
	dir := t.TempDir()
	data := []byte(`{
      "session_id": "` + testSessionUUID + `",
      "transcript_path": "/home/u/.claude/projects/x/s.jsonl",
      "cwd": "/home/u/repo",
      "permission_mode": "default",
      "hook_event_name": "Notification",
      "notification_type": "permission_prompt",
      "message": "Claude needs your permission to use Bash"
    }`)
	if err := Handle(HarnessClaudeCode, "", data, dir); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	src := &Source{Dir: dir, Alive: func(Entry) bool { return true }}
	hookSessions, err := src.Scan(context.Background())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	daemon := []fleet.Session{{
		ID: "2d3a7dbf", SessionID: testSessionUUID, Kind: fleet.KindBackground, Attachable: true,
		State: fleet.StateIdle, StateReason: fleet.ClaudeReason,
	}}
	merged := fleet.MergeAll(daemon, hookSessions)
	if len(merged) != 1 || !merged[0].InInbox() {
		t.Fatalf("the hook did not reach the Inbox: %+v", merged)
	}
}

// TestSharedPIDIsDroppedNotJoinedOn is the daemon case: every background
// session's hook has the SAME nearest agent ancestor (the daemon), so two
// entries report one pid. fleet.Merge uses PID as a last-resort join key, so
// keeping it would fold two unrelated sessions into one row; the uuid is the
// real key and must still carry the state.
func TestSharedPIDIsDroppedNotJoinedOn(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir,
		Entry{SessionID: "uuid-a", PID: 4242, State: fleet.StateNeedsInput, Reason: "hook Elicitation: asking a", Event: EventElicitation, At: now},
		Entry{SessionID: "uuid-b", PID: 4242, State: fleet.StateIdle, Reason: "hook Stop: done b", Event: EventStop, At: now},
	)
	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	got, err := src.Scan(context.Background())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Scan returned %d sessions, want 2: %+v", len(got), got)
	}
	for _, s := range got {
		if s.PID != 0 {
			t.Errorf("%s kept the shared pid %d", s.SessionID, s.PID)
		}
	}

	// Two daemon rows, joined by uuid, each keeping its own state.
	daemon := []fleet.Session{
		{ID: "a1", SessionID: "uuid-a", State: fleet.StateIdle, StateReason: fleet.ClaudeReason},
		{ID: "b1", SessionID: "uuid-b", State: fleet.StateIdle, StateReason: fleet.ClaudeReason},
	}
	merged := fleet.MergeAll(daemon, got)
	if len(merged) != 2 {
		t.Fatalf("a shared pid collapsed two sessions into %d rows: %+v", len(merged), merged)
	}
	for _, s := range merged {
		if s.SessionID == "uuid-a" && s.State != fleet.StateNeedsInput {
			t.Errorf("uuid-a state = %q, want needs_input", s.State)
		}
		if s.SessionID == "uuid-b" && s.State != fleet.StateIdle {
			t.Errorf("uuid-b state = %q, want idle", s.State)
		}
	}
}

// TestUniquePIDSurvives guards the fix from going too far: a pid only one
// entry claims is still the second join key, which is the whole reason the
// ancestor walk exists.
func TestUniquePIDSurvives(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	dir := t.TempDir()
	seed(t, dir,
		Entry{SessionID: "uuid-a", PID: 111, State: fleet.StateNeedsInput, Reason: "hook Elicitation: asking", Event: EventElicitation, At: now},
		Entry{SessionID: "uuid-b", PID: 222, State: fleet.StateIdle, Reason: "hook Stop: done", Event: EventStop, At: now},
	)
	src := &Source{Dir: dir, Now: func() time.Time { return now }, Alive: func(Entry) bool { return true }}
	got, _ := src.Scan(context.Background())
	pids := map[string]int{}
	for _, s := range got {
		pids[s.SessionID] = s.PID
	}
	if pids["uuid-a"] != 111 || pids["uuid-b"] != 222 {
		t.Fatalf("unique pids were dropped: %+v", pids)
	}
}
