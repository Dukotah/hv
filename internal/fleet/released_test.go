package fleet

import (
	"testing"
	"time"
)

// TestADeclinedPermissionPromptIsReleased is issue #67: declining fires no
// hook, so the needs_input report stood while the agent sat at its prompt.
func TestADeclinedPermissionPromptIsReleased(t *testing.T) {
	fired := time.Unix(1_700_000_000, 0)
	hook := Session{ID: "hook:u", PID: 9, State: StateNeedsInput, StateReason: "hook PermissionRequest", LastChange: fired, PermissionPrompt: true}
	screen := Session{ID: "pid:9", PID: 9, State: StateIdle, StateReason: "screen", ScreenAt: fired.Add(5 * time.Second)}

	for _, tc := range []struct {
		name string
		edit func(screen, hook *Session)
		want State
	}{
		{"idle prompt box after the dialog", func(_, _ *Session) {}, StateIdle},
		{"screen read as the dialog was being drawn", func(s, _ *Session) { s.ScreenAt = fired.Add(time.Second) }, StateNeedsInput},
		{"screen read before the hook", func(s, _ *Session) { s.ScreenAt = fired.Add(-time.Minute) }, StateNeedsInput},
		{"idle from the daemon listing, not a screen", func(s, _ *Session) { s.ScreenAt = time.Time{} }, StateNeedsInput},
		{"screen no rule could read", func(s, _ *Session) { s.State, s.ScreenAt = StateUnknown, time.Time{} }, StateNeedsInput},
		{"dialog still on the screen", func(s, _ *Session) { s.State = StateNeedsInput }, StateNeedsInput},
		{"a report that is not a permission dialog", func(_, h *Session) { h.PermissionPrompt = false }, StateNeedsInput},
		{"an undated report", func(_, h *Session) { h.LastChange = time.Time{} }, StateNeedsInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h := screen, hook
			tc.edit(&s, &h)
			got := Merge([]Session{s}, []Session{h})
			if len(got) != 1 || got[0].State != tc.want {
				t.Fatalf("got %+v, want one session in state %s", got, tc.want)
			}
			if tc.want == StateIdle && (!got[0].LastChange.IsZero() || got[0].StateReason != "screen") {
				t.Fatalf("a released report left its time or reason behind: %+v", got[0])
			}
		})
	}
}
