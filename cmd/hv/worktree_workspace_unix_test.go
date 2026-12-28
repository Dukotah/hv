//go:build !windows

package main

import (
	"slices"
	"testing"

	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
)

func TestHiddenWorkspaceAgentsProtectWorktreesAndSurviveInRoster(t *testing.T) {
	mgr := upDaemon(t)
	ctx := t.Context()
	dir := t.TempDir()
	spec := session.PaneSpec{Command: []string{"sleep", "60"}, Dir: dir}
	in, err := mgr.Create(ctx, session.CreateSpec{Name: "demo", First: &spec})
	if err != nil {
		t.Fatal(err)
	}
	ws := mgr.(session.Workspacer)
	check := func(want int) {
		t.Helper()
		names, err := agentsIn(ctx, dir)
		if err != nil || !slices.Equal(names, []string{"demo"}) {
			t.Errorf("agents in hidden worktree = %v, %v", names, err)
		}
		list, err := mgr.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := roster.FromSessions(list)
		if len(got) != 1 || len(got[0].Tree().Root.Leaves()) != want {
			t.Errorf("restore would lose an agent, want %d panes: %+v", want, got)
		}
	}
	if _, err := ws.CreateWorkspace(ctx, in.ID, "other"); err != nil {
		t.Fatal(err)
	}
	check(1)
	if _, err := mgr.NewPane(ctx, in.ID, session.PaneSpec{Command: spec.Command, Dir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	check(2)
	// The worktree is now in the second workspace. It is still in use.
	if _, err := ws.MovePaneToWorkspace(ctx, in.ID, in.Focused, "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.SwitchWorkspace(ctx, in.ID, "main"); err != nil {
		t.Fatal(err)
	}
	check(2)
}
