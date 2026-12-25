package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/aside"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/rank"
)

func TestResolveAgent(t *testing.T) {
	items := []rank.Item{
		{Session: fleet.Session{ID: "pid:1234@lq2x9k0", Name: "api"}},
		{Session: fleet.Session{ID: "pid:12@aa", Name: "web"}},
		{Session: fleet.Session{ID: "0f3c-uuid", Name: "web"}},
	}
	sids := map[string]string{"pid:1234@lq2x9k0": "s-api"}
	for ref, want := range map[string]string{
		"pid:1234@lq2x9k0": "pid:1234@lq2x9k0", // exact id
		"s-api":            "pid:1234@lq2x9k0", // its hv session
		"api":              "pid:1234@lq2x9k0", // its name
		"pid:1234":         "pid:1234@lq2x9k0", // a unique start of its id
		"0f3c":             "0f3c-uuid",
	} {
		got, err := resolveAgent(items, sids, ref)
		if err != nil || got.Session.ID != want {
			t.Errorf("resolveAgent(%q) = %q, %v; want %q", ref, got.Session.ID, err, want)
		}
	}
	for _, ref := range []string{"web", "pid:12", "nope", ""} {
		if got, err := resolveAgent(items, sids, ref); err == nil {
			t.Errorf("resolveAgent(%q) = %q, want an error (ambiguous or missing)", ref, got.Session.ID)
		}
	}
	if _, err := resolveAgent(items, sids, "web"); err == nil || !strings.Contains(err.Error(), "matches 2 agents") {
		t.Errorf("an ambiguous name should list the candidates: %v", err)
	}
}

// TestDaemonNotifierHonoursAside: the daemon keeps quiet about an agent set
// aside, drops a mark whose agent moved on or was replaced, and leaves alone
// marks for agents it does not run.
func TestDaemonNotifierHonoursAside(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	mk := func(id, sess string, pid int, st fleet.State) rank.Aside {
		a, err := rank.NewAside(fleet.Session{ID: id, PID: pid, State: st}, rank.AsideSnooze, time.Hour, now)
		if err != nil {
			t.Fatal(err)
		}
		a.Session = sess
		return a
	}
	marks := aside.Marks{
		"pid:1@a": mk("pid:1@a", "s1", 1, fleet.StateNeedsInput), // still waiting: held
		"pid:2@a": mk("pid:2@a", "s2", 2, fleet.StateNeedsInput), // now working: ended
		"pid:3@a": mk("pid:3@a", "s3", 3, fleet.StateNeedsInput), // restarted: ended
		"bg":      mk("bg", "", 0, fleet.StateNeedsInput),        // not hv's: untouched
	}
	agents := []agentapi.Agent{
		{ID: "s1", PID: 1, State: agentapi.StateNeedsInput, Bucket: agentapi.BucketWaiting},
		{ID: "s2", PID: 2, State: agentapi.StateWorking, Bucket: agentapi.BucketWorking},
		{ID: "s3", PID: 33, State: agentapi.StateNeedsInput, Bucket: agentapi.BucketWaiting},
		{ID: "s4", PID: 4, State: agentapi.StateNeedsInput, Bucket: agentapi.BucketWaiting},
	}
	obs := agentObservations(agents)
	ended := asideObservations(obs, agents, marks, now.Add(time.Minute))
	got := []notify.Status{obs[0].Status, obs[1].Status, obs[2].Status, obs[3].Status}
	want := []notify.Status{notify.StatusOther, notify.StatusOther, notify.StatusWaiting, notify.StatusWaiting}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("statuses = %v, want %v", got, want)
	}
	if len(ended) != 2 || !strings.Contains(strings.Join(ended, ","), "pid:2@a") || !strings.Contains(strings.Join(ended, ","), "pid:3@a") {
		t.Fatalf("ended = %v, want pid:2@a and pid:3@a", ended)
	}

	// The snooze runs out: the agent is waiting again for the notifier.
	obs = agentObservations(agents)
	ended = asideObservations(obs, agents, marks, now.Add(time.Hour))
	if obs[0].Status != notify.StatusWaiting || !strings.Contains(strings.Join(ended, ","), "pid:1@a") {
		t.Fatalf("after the snooze: status %v ended %v", obs[0].Status, ended)
	}
}
