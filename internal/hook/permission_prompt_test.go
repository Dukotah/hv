package hook

import (
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
)

// Only a permission dialog on the session's own screen may later be released
// by that screen (fleet.Released).
func TestWhichReportsAreAPermissionPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, event, payload string
		want                 bool
	}{
		{"request", EventPermissionRequest, `{"session_id":"u","tool_name":"Bash"}`, true},
		{"notification", EventNotification, `{"session_id":"u","notification_type":"permission_prompt","message":"Claude needs your permission"}`, true},
		{"agent needs input", EventNotification, `{"session_id":"u","notification_type":"agent_needs_input","message":"which branch?"}`, false},
		{"a worker's prompt", EventNotification, `{"session_id":"u","notification_type":"worker_permission_prompt"}`, false},
		{"a subagent's request", EventPermissionRequest, `{"session_id":"u","agent_id":"sub","tool_name":"Bash"}`, false},
		{"end of turn", EventStop, `{"session_id":"u"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := Handle("claude-code", tc.event, []byte(tc.payload), dir); err != nil {
				t.Fatal(err)
			}
			// Through the file: the reader is another process.
			entries, err := (&Store{Dir: dir}).Load()
			if err != nil || len(entries) != 1 {
				t.Fatalf("entries = %+v, err = %v", entries, err)
			}
			s := entries[0].Session()
			if s.PermissionPrompt != tc.want {
				t.Fatalf("PermissionPrompt = %v, want %v (%+v)", s.PermissionPrompt, tc.want, s)
			}
			if tc.want && s.State != fleet.StateNeedsInput {
				t.Fatalf("state = %s", s.State)
			}
		})
	}
}
