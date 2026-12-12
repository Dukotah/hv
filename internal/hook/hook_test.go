package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"tuios.dev/harness"
)

// payloadJSON builds a hook payload the way the installed Claude Code CLI
// does: the base object (session_id, transcript_path, cwd, scratchpad_dir,
// prompt_id, permission_mode, agent_id, agent_type) plus the event's own
// fields. Verified against the CLI's own hook-input builder.
func payloadJSON(t *testing.T, event string, extra map[string]any) []byte {
	t.Helper()
	m := map[string]any{
		"session_id":      "11111111-2222-3333-4444-555555555555",
		"transcript_path": "/home/u/.claude/projects/x/11111111.jsonl",
		"cwd":             "/home/u/repo",
		"permission_mode": "default",
		"agent_type":      "",
		"hook_event_name": event,
	}
	for k, v := range extra {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClassify(t *testing.T) {
	tests := []struct {
		name       string
		event      string
		p          payload
		wantState  fleet.State
		wantKind   string
		wantEnded  bool
		reasonHas  []string
		reasonLack []string
	}{
		{
			name: "UserPromptSubmit is working", event: EventUserPromptSubmit,
			p: payload{Prompt: "fix the build"}, wantState: fleet.StateWorking,
			reasonHas: []string{"hook UserPromptSubmit", "fix the build"},
		},
		{
			name: "PreToolUse is working and names the tool", event: EventPreToolUse,
			p: payload{ToolName: "Bash"}, wantState: fleet.StateWorking,
			reasonHas: []string{"hook PreToolUse", "Bash"},
		},
		{
			name: "PostToolUse is working", event: EventPostToolUse,
			p: payload{ToolName: "Edit"}, wantState: fleet.StateWorking,
			reasonHas: []string{"hook PostToolUse"},
		},
		{
			name: "PreCompact is working", event: EventPreCompact,
			wantState: fleet.StateWorking, reasonHas: []string{"hook PreCompact", "compacting"},
		},
		{
			name: "Stop is idle, not needs_input", event: EventStop,
			p: payload{LastAssistantMessage: "done, tests pass"}, wantState: fleet.StateIdle,
			reasonHas: []string{"hook Stop", "end of its turn", "done, tests pass"},
		},
		{
			name: "Stop with stop_hook_active says so", event: EventStop,
			p: payload{StopHookActive: true}, wantState: fleet.StateIdle,
			reasonHas: []string{"already continued once"},
		},
		{
			name: "SubagentStop says nothing about the session", event: EventSubagentStop,
			wantState: fleet.StateUnknown, reasonHas: []string{"hook SubagentStop", "subagent"},
		},
		{
			name: "TeammateIdle is idle", event: EventTeammateIdle,
			p: payload{TeammateName: "scout"}, wantState: fleet.StateIdle,
			reasonHas: []string{"hook TeammateIdle", "scout"},
		},
		{
			name: "PermissionRequest is needs_input", event: EventPermissionRequest,
			p: payload{ToolName: "Bash"}, wantState: fleet.StateNeedsInput,
			wantKind:  harness.PromptKindApproval,
			reasonHas: []string{"hook PermissionRequest", "permission", "Bash"},
		},
		{
			name: "Elicitation is needs_input", event: EventElicitation,
			p: payload{Message: "Which account?"}, wantState: fleet.StateNeedsInput,
			wantKind:  harness.PromptKindQuestion,
			reasonHas: []string{"hook Elicitation", "Which account?"},
		},
		{
			name: "Notification permission_prompt is needs_input", event: EventNotification,
			p:         payload{NotificationType: "permission_prompt", Message: "Claude needs your permission to use Bash"},
			wantState: fleet.StateNeedsInput, wantKind: harness.PromptKindApproval,
			reasonHas: []string{"hook Notification(permission_prompt)", "permission"},
		},
		{
			// Sent a minute after every finished turn; needs_input here made
			// each finished agent a false "waiting on you".
			name: "Notification idle_prompt is idle, not needs_input", event: EventNotification,
			p:         payload{NotificationType: "idle_prompt", Message: "Claude is waiting for your input"},
			wantState: fleet.StateIdle,
			reasonHas: []string{"idle_prompt", "turn finished"},
		},
		{
			name: "Notification agent_needs_input is needs_input", event: EventNotification,
			p:         payload{NotificationType: "agent_needs_input"},
			wantState: fleet.StateNeedsInput,
			reasonHas: []string{"agent_needs_input"},
		},
		{
			name: "Notification elicitation_dialog is needs_input", event: EventNotification,
			p: payload{NotificationType: "elicitation_dialog"}, wantState: fleet.StateNeedsInput,
		},
		{
			name: "Notification agent_completed is idle", event: EventNotification,
			p: payload{NotificationType: "agent_completed"}, wantState: fleet.StateIdle,
			reasonHas: []string{"agent_completed", "finished"},
		},
		{
			name: "Notification auth_success is unknown, with the raw type", event: EventNotification,
			p: payload{NotificationType: "auth_success"}, wantState: fleet.StateUnknown,
			reasonHas: []string{"Notification(auth_success)", "does not map"},
		},
		{
			name: "Notification quota_auto_resume_fired is not a guess at limit_reached", event: EventNotification,
			p: payload{NotificationType: "quota_auto_resume_fired"}, wantState: fleet.StateUnknown,
			reasonHas: []string{"quota_auto_resume_fired"},
		},
		{
			name: "SessionStart does not guess", event: EventSessionStart,
			p: payload{Source: "startup"}, wantState: fleet.StateUnknown,
			reasonHas: []string{"hook SessionStart", "does not say"},
		},
		{
			name: "SessionEnd is done and terminal", event: EventSessionEnd,
			p: payload{Reason: "clear"}, wantState: fleet.StateDone, wantEnded: true,
			reasonHas: []string{"hook SessionEnd", "clear"},
		},
		{
			name: "an event hv has never heard of is unknown, named", event: "SomeFutureEvent",
			wantState: fleet.StateUnknown,
			reasonHas: []string{"hook SomeFutureEvent", "does not map"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classify(tc.event, tc.p)
			if got.state != tc.wantState {
				t.Errorf("state = %q, want %q", got.state, tc.wantState)
			}
			if got.ended != tc.wantEnded {
				t.Errorf("ended = %v, want %v", got.ended, tc.wantEnded)
			}
			if tc.wantKind != "" && got.promptKind != tc.wantKind {
				t.Errorf("promptKind = %q, want %q", got.promptKind, tc.wantKind)
			}
			if got.reason == "" {
				t.Fatal("reason is empty, and fleet's contract makes it mandatory")
			}
			if !strings.HasPrefix(got.reason, "hook ") {
				t.Errorf("reason %q must start by naming the hook", got.reason)
			}
			for _, want := range tc.reasonHas {
				if !strings.Contains(got.reason, want) {
					t.Errorf("reason %q does not mention %q", got.reason, want)
				}
			}
			for _, bad := range tc.reasonLack {
				if strings.Contains(got.reason, bad) {
					t.Errorf("reason %q should not mention %q", got.reason, bad)
				}
			}
		})
	}
}

// TestClassifyNeverInventsNeedsInput is the cry-wolf guard: only the events
// that really mean "a human is being asked" may land in the Inbox.
func TestClassifyNeverInventsNeedsInput(t *testing.T) {
	for _, ev := range []string{
		EventSessionStart, EventSessionEnd, EventUserPromptSubmit, EventPreToolUse,
		EventPostToolUse, EventStop, EventSubagentStop, EventSubagentStart,
		EventPreCompact, EventPostCompact, EventTeammateIdle, "Whatever",
	} {
		got := classify(ev, payload{Message: "Do you want to proceed?"})
		if got.state == fleet.StateNeedsInput || got.state == fleet.StateLimitReached {
			t.Errorf("%s classified into the Inbox as %q", ev, got.state)
		}
	}
}

func TestHandleWritesEntry(t *testing.T) {
	dir := t.TempDir()
	data := payloadJSON(t, EventNotification, map[string]any{
		"notification_type": "permission_prompt",
		"message":           "Claude needs your permission to use Bash",
	})
	if err := Handle(HarnessClaudeCode, "", data, dir); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	entries, err := (&Store{Dir: dir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	e := entries[0]
	if e.SessionID != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("SessionID = %q", e.SessionID)
	}
	if e.State != fleet.StateNeedsInput {
		t.Errorf("State = %q, want needs_input", e.State)
	}
	if e.Event != EventNotification {
		t.Errorf("Event = %q", e.Event)
	}
	if e.Harness != HarnessClaudeCode {
		t.Errorf("Harness = %q", e.Harness)
	}
	if e.CWD != "/home/u/repo" {
		t.Errorf("CWD = %q", e.CWD)
	}
	if e.Transcript == "" {
		t.Error("Transcript not recorded")
	}
	if e.PromptKind != harness.PromptKindApproval {
		t.Errorf("PromptKind = %q", e.PromptKind)
	}
	if e.At.IsZero() {
		t.Error("At not stamped")
	}
	if time.Since(e.At) > time.Minute {
		t.Errorf("At = %v, not now", e.At)
	}
}

func TestHandleUsesExplicitEventOverPayload(t *testing.T) {
	dir := t.TempDir()
	// The installed entry passes the event on the command line; a payload from
	// a future CLI might name it differently. The command line wins, because
	// it is what hv itself wrote.
	data := payloadJSON(t, "SomethingElse", nil)
	if err := Handle(HarnessClaudeCode, EventStop, data, dir); err != nil {
		t.Fatal(err)
	}
	entries, _ := (&Store{Dir: dir}).Load()
	if len(entries) != 1 || entries[0].Event != EventStop || entries[0].State != fleet.StateIdle {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestHandleIsSilentOnGarbage(t *testing.T) {
	tests := []struct {
		name    string
		event   string
		payload string
	}{
		{"empty everything", "", ""},
		{"no event name anywhere", "", `{"session_id":"abc"}`},
		{"truncated json", EventStop, `{"session_id":"abc`},
		{"not json at all", EventStop, "panic: runtime error\n"},
		{"json array", EventStop, `[1,2,3]`},
		{"json string", EventStop, `"hello"`},
		{"no session id", EventStop, `{"cwd":"/x"}`},
		{"blank session id", EventStop, `{"session_id":"   "}`},
		{"event name is shell noise", "Stop; rm -rf /", `{"session_id":"abc"}`},
		{"event name with a slash", "../Stop", `{"session_id":"abc"}`},
		{"absurd event name", strings.Repeat("A", 500), `{"session_id":"abc"}`},
		{"null payload", EventStop, "null"},
		{"session id is not a string", EventStop, `{"session_id":42}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := Handle(HarnessClaudeCode, tc.event, []byte(tc.payload), dir); err != nil {
				t.Fatalf("Handle returned %v; a hook must never fail the agent", err)
			}
			names, err := os.ReadDir(dir)
			if err == nil && len(names) != 0 {
				t.Fatalf("wrote %d files for garbage input", len(names))
			}
		})
	}
}

func TestHandleDefaultsHarnessName(t *testing.T) {
	dir := t.TempDir()
	if err := Handle("", EventStop, payloadJSON(t, EventStop, nil), dir); err != nil {
		t.Fatal(err)
	}
	entries, _ := (&Store{Dir: dir}).Load()
	if len(entries) != 1 || entries[0].Harness != HarnessClaudeCode {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestHandleStdin(t *testing.T) {
	dir := t.TempDir()
	data := payloadJSON(t, EventStop, map[string]any{"last_assistant_message": "all green"})
	if err := HandleStdin(HarnessClaudeCode, "", bytes.NewReader(data), dir); err != nil {
		t.Fatal(err)
	}
	entries, _ := (&Store{Dir: dir}).Load()
	if len(entries) != 1 || entries[0].State != fleet.StateIdle {
		t.Fatalf("entries = %+v", entries)
	}

	// A nil reader is not a crash: the event alone is still a valid call, it
	// simply has no session to key on and writes nothing.
	if err := HandleStdin(HarnessClaudeCode, EventStop, nil, t.TempDir()); err != nil {
		t.Fatalf("HandleStdin(nil): %v", err)
	}
}

func TestHandleStdinCapsRead(t *testing.T) {
	dir := t.TempDir()
	// A writer that never stops. The cap is what keeps the hook from reading
	// forever inside the user's agent.
	endless := endlessReader{}
	if err := HandleStdin(HarnessClaudeCode, EventStop, endless, dir); err != nil {
		t.Fatalf("HandleStdin: %v", err)
	}
	// The bytes are not valid JSON, so nothing is written — the point of the
	// test is that it RETURNS.
	names, _ := os.ReadDir(dir)
	if len(names) != 0 {
		t.Fatalf("wrote %d files", len(names))
	}
}

type endlessReader struct{}

func (endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func TestClean(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"plain", "hello", 10, "hello"},
		{"newlines collapse", "a\nb\n\nc", 10, "a b c"},
		{"tabs collapse", "a\t\tb", 10, "a b"},
		{"ansi escape stripped", "\x1b[31mred\x1b[0m", 20, "[31mred[0m"},
		{"control chars dropped", "a\x00\x07b", 10, "ab"},
		{"line separators dropped", "a b", 10, "ab"},
		{"truncated with ellipsis", "abcdefghij", 4, "abcd…"},
		{"empty", "", 10, ""},
		{"only whitespace", " \n\t ", 10, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := clean(tc.in, tc.max); got != tc.want {
				t.Fatalf("clean(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
	// Multi-byte runes are never split by the cap.
	if got := clean(strings.Repeat("é", 10), 4); got != "éééé…" {
		t.Fatalf("clean over runes = %q", got)
	}
}

func TestReasonNamesTheEvent(t *testing.T) {
	r := reasonf(EventStop, "detail", "message\nwith newline")
	if !strings.HasPrefix(r, "hook Stop: detail") {
		t.Fatalf("reason = %q", r)
	}
	if strings.Contains(r, "\n") {
		t.Fatalf("reason is multi-line: %q", r)
	}
}

// TestHandleLatency is docs/ROADMAP.md's acceptance criterion: a hook
// invocation returns in under 50ms. It runs inside the user's agent, so this
// is a product requirement, not a nicety. The budget here is deliberately
// loose (the criterion is 50ms; the assertion allows 10x) because this is a
// regression guard against someone adding a lock, an fsync or a network call,
// not a benchmark — a CI box under load must not make it flap.
func TestHandleLatency(t *testing.T) {
	dir := t.TempDir()
	data := []byte(`{"session_id":"` + testLatencySession + `","cwd":"/repo","notification_type":"permission_prompt","message":"Claude needs your permission to use Bash"}`)
	// Warm the directory so the first MkdirAll is not counted as the cost of
	// every later hook.
	if err := Handle(HarnessClaudeCode, EventNotification, data, dir); err != nil {
		t.Fatal(err)
	}
	const runs = 50
	start := time.Now()
	for i := 0; i < runs; i++ {
		if err := Handle(HarnessClaudeCode, EventNotification, data, dir); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	per := time.Since(start) / runs
	if per > 500*time.Millisecond {
		t.Fatalf("Handle averaged %v per call; the roadmap's budget is 50ms", per)
	}
	t.Logf("Handle averaged %v per call (budget 50ms)", per)
}

const testLatencySession = "99999999-8888-7777-6666-555555555555"

// TestHandleNeverPanics feeds Handle the shapes a real agent could actually
// hand it — truncated JSON, a huge field, wrong types, a traversal id, no
// bytes at all — because a panic here is a crashed hook, and a crashed hook is
// a non-zero exit, which on some events BLOCKS the user's tool call.
func TestHandleNeverPanics(t *testing.T) {
	dir := t.TempDir()
	payloads := []string{
		"",
		"{",
		"null",
		"[]",
		`"a string"`,
		"0",
		`{"session_id":null}`,
		`{"session_id":123}`,
		`{"session_id":{"a":1}}`,
		`{"session_id":"` + strings.Repeat("x", 5000) + `"}`,
		`{"session_id":"../../.claude/settings.json","message":"x"}`,
		`{"session_id":"ok","notification_type":["a"],"message":42}`,
		`{"session_id":"ok","message":"` + strings.Repeat("é", 2000) + `"}`,
		`{"session_id":"ok","hook_event_name":"` + strings.Repeat("A", 200) + `"}`,
		`{"session_id":"ok","hook_event_name":"rm -rf /"}`,
		"\x00\x01\x02",
	}
	events := []string{"", "Stop", "Notification", "rm -rf /", strings.Repeat("A", 300), "Sess ionEnd"}
	for _, p := range payloads {
		for _, ev := range events {
			if err := Handle(HarnessClaudeCode, ev, []byte(p), dir); err != nil {
				t.Errorf("Handle(%q, %q) errored: %v", ev, trunc(p), err)
			}
		}
	}
	// Whatever it wrote, the store must still read back cleanly, and nothing
	// may have escaped the state directory.
	if _, err := (&Store{Dir: dir}).Load(); err != nil {
		t.Errorf("Load after the garbage run: %v", err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.IsDir() {
			t.Errorf("a payload created a directory: %s", e.Name())
		}
		if strings.ContainsAny(e.Name(), `/\`) {
			t.Errorf("a payload escaped the state dir: %q", e.Name())
		}
	}
}

func trunc(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}
