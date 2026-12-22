package agentapi

import (
	"context"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
)

// TestStatusReleasesADeclinedPrompt is issue #67 as `hv status`, `hv wait` and
// the daemon's notifier see it: the same rule as fleet.Merge, over a real
// Claude screen.
func TestStatusReleasesADeclinedPrompt(t *testing.T) {
	for _, tc := range []struct {
		name string
		snap *pane.Snapshot
		ago  time.Duration
		perm bool
		want string
	}{
		{"declined, back at the prompt", claudeIdleWith("", pane.Style{}), time.Minute, true, StateIdle},
		{"dialog still open", claudeApproval(), time.Minute, true, StateNeedsInput},
		{"dialog only just reported", claudeIdleWith("", pane.Style{}), 0, true, StateNeedsInput},
		{"not a dialog", claudeIdleWith("", pane.Style{}), time.Minute, false, StateNeedsInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, _ := claudeAPI(tc.snap)
			api.Hooks = func(context.Context) []fleet.Session {
				return []fleet.Session{{ID: "hook:u", PID: 10, State: fleet.StateNeedsInput, StateReason: "hook PermissionRequest", LastChange: time.Now().Add(-tc.ago), PermissionPrompt: tc.perm}}
			}
			ag, err := api.Status(context.Background(), "pt-alpha")
			if err != nil || ag.State != tc.want {
				t.Fatalf("state = %s (%s), err = %v; want %s", ag.State, ag.Why, err, tc.want)
			}
		})
	}
}
