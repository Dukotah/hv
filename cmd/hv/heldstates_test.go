package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/daemon"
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

type splitConn struct{ agentapi.Conn }

func (splitConn) ListSessions(context.Context) ([]daemon.SessionInfo, error) {
	return []daemon.SessionInfo{{ID: "s", Panes: []daemon.PaneInfo{
		{ID: "first", PID: 11},
		{ID: "split", PID: 22},
		{ID: "gone", PID: 33, Exited: true},
	}}}, nil
}

func (splitConn) FetchSnapshot(context.Context, daemon.SnapshotFetchRequest) (daemon.SnapshotFetchResponse, error) {
	return daemon.SnapshotFetchResponse{}, errors.New("no screen")
}

func TestWatchAgentsTimesSplitsWithoutChangingTargets(t *testing.T) {
	at := time.Unix(1700000000, 0)
	api := &agentapi.API{Conn: splitConn{}, Hooks: func(context.Context) []fleet.Session {
		return []fleet.Session{
			{PID: 11, State: fleet.StateWorking},
			{PID: 22, State: fleet.StateNeedsInput, LastChange: at},
		}
	}}
	agents, readings, _, err := watchAgents(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].PaneID != "first" || agents[0].State != agentapi.StateWorking {
		t.Fatalf("notification and overseer targets = %+v, want only the first pane", agents)
	}
	if len(readings) != 2 || readings[0].PaneID != "first" || readings[0].State != fleet.StateWorking {
		t.Fatalf("readings = %+v, want both live panes", readings)
	}
	if r := readings[1]; r.SessionID != "s" || r.PaneID != "split" || r.State != fleet.StateNeedsInput || !r.At.Equal(at) {
		t.Fatalf("split = %+v, want waiting since %v", r, at)
	}
}
