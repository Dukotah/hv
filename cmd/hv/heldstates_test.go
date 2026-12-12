package main

import (
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/fleet"
)

func TestPaneReadings(t *testing.T) {
	hookAt := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	got := paneReadings([]agentapi.Agent{
		{ID: "s1", PaneID: "p1", State: agentapi.StateNeedsInput, LastChange: hookAt},
		{ID: "s2", PaneID: "p1", State: agentapi.StateWorking},
		{ID: "s3", PaneID: "p1", State: agentapi.StateExited, Exited: true},
		{ID: "s4", State: agentapi.StateUnknown}, // a session with no pane
	})
	if len(got) != 2 {
		t.Fatalf("readings = %+v, want s1 and s2 only", got)
	}
	if r := got[0]; r.SessionID != "s1" || r.PaneID != "p1" || r.State != fleet.StateNeedsInput || !r.At.Equal(hookAt) {
		t.Fatalf("s1 = %+v", r)
	}
	if r := got[1]; r.SessionID != "s2" || r.State != fleet.StateWorking || !r.At.IsZero() {
		t.Fatalf("s2 = %+v", r)
	}
}
