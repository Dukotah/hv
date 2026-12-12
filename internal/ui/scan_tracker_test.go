package ui

import (
	"context"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
)

type stateSource struct{ sessions []fleet.Session }

func (s *stateSource) Name() string { return "test" }
func (s *stateSource) Scan(context.Context) ([]fleet.Session, error) {
	return append([]fleet.Session(nil), s.sessions...), nil
}

// TestScanLoopStampsTransitions: the Console's poll is where a session is seen
// twice, so it is where LastChange gets stamped — on the transition, and not
// on every poll.
func TestScanLoopStampsTransitions(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	src := &stateSource{sessions: []fleet.Session{
		{ID: "a", State: fleet.StateWorking, StateReason: "r", StartedAt: t0.Add(-time.Hour)},
		{ID: "b", State: fleet.StateWorking, StateReason: "r", StartedAt: t0.Add(-2 * time.Hour)},
	}}
	tr := rank.NewTracker()
	scan := func(sec int) []rank.Item {
		return scanWith(context.Background(), []fleet.Source{src}, t0.Add(time.Duration(sec)*time.Second), nil, tr, nil).Items
	}
	scan(0)
	src.sessions[0].State = fleet.StateNeedsInput // a starts waiting at 2s
	scan(2)
	scan(4)
	src.sessions[1].State = fleet.StateNeedsInput // b, seen at 60s
	items := scan(60)
	if items[0].Session.ID != "a" || items[1].Session.ID != "b" {
		t.Fatalf("order = %s, %s; want a (waiting since 2s) before b (since 60s)", items[0].Session.ID, items[1].Session.ID)
	}
	if got := items[0].Session.LastChange; !got.Equal(t0.Add(2 * time.Second)) {
		t.Fatalf("a's LastChange = %v, want the poll that saw the change", got)
	}
}
