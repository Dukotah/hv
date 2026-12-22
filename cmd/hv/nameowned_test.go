package main

import (
	"context"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
)

type listManager struct {
	session.Manager
	infos []session.Info
}

func (l listManager) List(context.Context) ([]session.Info, error) { return l.infos, nil }

// TestOnceNamesAnAgentAsStatusDoes is issue #69: `hv -once` showed Claude's
// conversation title, which `hv status`, `hv send` and the Console do not know.
func TestOnceNamesAnAgentAsStatusDoes(t *testing.T) {
	items := []rank.Item{
		{Session: fleet.Session{ID: "pid:10", PID: 10, Name: "Greeting"}},
		{Session: fleet.Session{ID: "pid:20", PID: 20, Name: "elsewhere"}},
		{Session: fleet.Session{ID: "bg", Name: "background job"}},
		{Session: fleet.Session{ID: "pid:30", PID: 30, Name: "reused pid"}},
	}
	nameOwned(context.Background(), items, listManager{infos: []session.Info{
		{ID: "s1", Name: "alpha", Panes: []session.PaneInfo{{ID: "p1", Pid: 10}}},
		{ID: "s2", Name: "gone", Panes: []session.PaneInfo{{ID: "p1", Pid: 30, Exited: true}, {ID: "p2"}}},
	}})
	for i, want := range []string{"alpha", "elsewhere", "background job", "reused pid"} {
		if got := items[i].Session.Name; got != want {
			t.Errorf("row %d = %q, want %q", i, got, want)
		}
	}
	nameOwned(context.Background(), items, nil)
}
