package agentapi

import (
	"context"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
)

func TestExitOutcome(t *testing.T) {
	tests := []struct {
		code             int
		err              string
		outcome, summary string
	}{
		{0, "", ExitFinished, "finished: exit 0"},
		{3, "exit status 3", ExitFailed, "failed: exit 3"},
		{3, "", ExitFailed, "failed: exit 3"},
		{-1, "signal: killed", ExitFailed, "failed: signal: killed"},
		{0, "wait: something broke", ExitFailed, "failed: wait: something broke"}, // a contradiction is never "ok"
		{-1, "", ExitUnknown, "exited: status unknown"},                           // never guessed as success
		{0xC000013A, "exit status 0xC000013A (STATUS_CONTROL_C_EXIT: interrupted by ctrl-c or a closed console)", ExitFailed,
			"failed: exit status 0xC000013A (STATUS_CONTROL_C_EXIT: interrupted by ctrl-c or a closed console)"},
	}
	for _, tc := range tests {
		o, s := ExitOutcome(tc.code, tc.err)
		if o != tc.outcome || s != tc.summary {
			t.Errorf("ExitOutcome(%d, %q) = %q, %q; want %q, %q", tc.code, tc.err, o, s, tc.outcome, tc.summary)
		}
	}
}

// TestStatusOfAnExitedAgent: hv status / agent_status say finished vs failed in
// why, carry the code and the reason, and date the exit.
func TestStatusOfAnExitedAgent(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	exitedAt := now.Add(-30 * time.Second)
	for _, tc := range []struct {
		name, err, wantWhy string
		code               int
	}{
		{"clean", "", "finished: exit 0", 0},
		{"failed", "exit status 2", "failed: exit 2", 2},
		{"killed", "signal: killed", "failed: signal: killed", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &API{
				Conn: &fakeConn{list: []daemon.SessionInfo{{ID: "s1", Name: "w", Panes: []daemon.PaneInfo{{
					ID: "p1", PID: 10, Command: []string{"claude"},
					Exited: true, ExitCode: tc.code, ExitErr: tc.err, ExitedAt: exitedAt,
				}}}}},
				Now: func() time.Time { return now },
			}
			ag, err := api.Status(context.Background(), "w")
			if err != nil {
				t.Fatal(err)
			}
			if ag.State != StateExited || ag.Bucket != BucketExited || ag.ExitCode == nil || *ag.ExitCode != tc.code {
				t.Fatalf("agent = %+v", ag)
			}
			if len(ag.Why) < len(tc.wantWhy) || ag.Why[:len(tc.wantWhy)] != tc.wantWhy {
				t.Fatalf("why = %q, want it to lead with %q", ag.Why, tc.wantWhy)
			}
			if ag.ExitReason != tc.err {
				t.Fatalf("exitReason = %q, want %q", ag.ExitReason, tc.err)
			}
			if !ag.LastChange.Equal(exitedAt) || ag.SinceSeconds == nil || *ag.SinceSeconds != 30 {
				t.Fatalf("lastChange = %v since %v", ag.LastChange, ag.SinceSeconds)
			}
		})
	}
}
