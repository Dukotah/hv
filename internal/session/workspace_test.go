package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

func TestMuxWorkspaceLifecycle(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()

	s, err := m.Create(ctx, CreateSpec{Name: "app", Cols: 100, Rows: 30, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Workspace != "main" || len(s.Workspaces) != 1 || s.Workspaces[0] != (WorkspaceInfo{Name: "main", Panes: 1}) {
		t.Fatalf("initial workspaces = %q %+v", s.Workspace, s.Workspaces)
	}

	// Create explicit named workspace: becomes active and empty.
	info, err := m.CreateWorkspace(ctx, s.ID, "build")
	if err != nil {
		t.Fatalf("CreateWorkspace(build): %v", err)
	}
	if info.Workspace != "build" || len(info.ActivePanes()) != 0 || len(info.Panes) != 1 || info.Panes[0].Workspace != "main" {
		t.Fatalf("after create build: ws=%q panes=%d", info.Workspace, len(info.Panes))
	}
	if len(info.Workspaces) != 2 || info.Workspaces[0].Name != "main" || info.Workspaces[0].Panes != 1 ||
		info.Workspaces[1].Name != "build" || info.Workspaces[1].Panes != 0 {
		t.Fatalf("workspaces = %+v", info.Workspaces)
	}

	// Create auto-named workspace when name is empty.
	info, err = m.CreateWorkspace(ctx, s.ID, "")
	if err != nil {
		t.Fatalf("CreateWorkspace(auto): %v", err)
	}
	if info.Workspace != "ws3" || len(info.Workspaces) != 3 {
		t.Fatalf("auto workspace = %q (%+v)", info.Workspace, info.Workspaces)
	}

	// Rename active workspace (oldName="" targets active).
	info, err = m.RenameWorkspace(ctx, s.ID, "", "logs")
	if err != nil {
		t.Fatalf("RenameWorkspace(active->logs): %v", err)
	}
	if info.Workspace != "logs" || info.Workspaces[2].Name != "logs" {
		t.Fatalf("after rename: ws=%q list=%+v", info.Workspace, info.Workspaces)
	}

	// Rename inactive workspace by name.
	info, err = m.RenameWorkspace(ctx, s.ID, "build", "tests")
	if err != nil {
		t.Fatalf("RenameWorkspace(build->tests): %v", err)
	}
	if info.Workspace != "logs" || info.Workspaces[1].Name != "tests" {
		t.Fatalf("after inactive rename: ws=%q list=%+v", info.Workspace, info.Workspaces)
	}

	// Switch back to main.
	info, err = m.SwitchWorkspace(ctx, s.ID, "main")
	if err != nil {
		t.Fatalf("SwitchWorkspace(main): %v", err)
	}
	if info.Workspace != "main" || len(info.Panes) != 1 {
		t.Fatalf("after switch main: ws=%q panes=%d", info.Workspace, len(info.Panes))
	}

	// Close empty inactive workspace.
	info, err = m.CloseWorkspace(ctx, s.ID, "tests")
	if err != nil {
		t.Fatalf("CloseWorkspace(tests): %v", err)
	}
	if len(info.Workspaces) != 2 || info.Workspace != "main" {
		t.Fatalf("after close tests: ws=%q list=%+v", info.Workspace, info.Workspaces)
	}
}

func TestMuxInactiveWorkspacePanesKeepRunningAndKeepSize(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t, func(o *Options) {
		o.NewBackend = func(cols, rows, scrollback int) pane.PaneBackend {
			return pane.NewVT(cols, rows, scrollback)
		}
	})
	ctx := context.Background()

	s, err := m.Create(ctx, CreateSpec{Name: "app", Cols: 100, Rows: 30, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p1 := s.Panes[0].ID
	r1 := fs.at(0)
	if c, r := r1.size(); c != 100 || r != 30 {
		t.Fatalf("p1 initial size = %dx%d, want 100x30", c, r)
	}

	// Create a second workspace and open two split panes there.
	if _, err := m.CreateWorkspace(ctx, s.ID, "work"); err != nil {
		t.Fatal(err)
	}
	p2, err := m.NewPane(ctx, s.ID, echoSpec())
	if err != nil {
		t.Fatal(err)
	}
	p3, err := m.NewPane(ctx, s.ID, echoSpec())
	if err != nil {
		t.Fatal(err)
	}
	r2, r3 := fs.at(1), fs.at(2)

	// Resize the viewport while "work" is active: work's panes resize,
	// inactive p1 in "main" keeps its 100x30 size and is never closed.
	if err := m.Resize(ctx, s.ID, "c1", 120, 30); err != nil {
		t.Fatal(err)
	}
	if c, r := r1.size(); c != 100 || r != 30 {
		t.Fatalf("inactive p1 resized to %dx%d, want preserved 100x30", c, r)
	}
	if r1.closeCount() != 0 {
		t.Fatalf("inactive p1 was closed (%d)", r1.closeCount())
	}
	w2c, w2r := r2.size()
	w3c, w3r := r3.size()
	if w2c+w3c != 120 || w2r != 30 || w3r != 30 {
		t.Fatalf("active work panes = %dx%d + %dx%d, want sum 120x30", w2c, w2r, w3c, w3r)
	}

	// While "work" is active, p1 keeps running and produces output.
	r1.emit([]byte("RUNNING_WHILE_INACTIVE"))

	// Switch back to "main": p1 updates to current viewport 120x30, keeps its
	// live output, and work's panes keep their sizes and stay alive.
	info, err := m.SwitchWorkspace(ctx, s.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if info.Workspace != "main" || len(info.Panes) != 3 || len(info.ActivePanes()) != 1 || info.ActivePanes()[0].ID != p1 {
		t.Fatalf("switched back to main: %+v", info)
	}
	if c, r := r1.size(); c != 120 || r != 30 {
		t.Fatalf("p1 size after switching back = %dx%d, want 120x30", c, r)
	}
	if c, r := r2.size(); c != w2c || r != w2r {
		t.Fatalf("inactive p2 changed size to %dx%d, want %dx%d", c, r, w2c, w2r)
	}
	if c, r := r3.size(); c != w3c || r != w3r {
		t.Fatalf("inactive p3 changed size to %dx%d, want %dx%d", c, r, w3c, w3r)
	}
	if r2.closeCount() != 0 || r3.closeCount() != 0 {
		t.Fatal("inactive panes in work were closed on switch")
	}
	be, ok := m.Backend(s.ID, p1)
	if !ok {
		t.Fatal("missing backend for p1")
	}
	snap, err := be.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(pane.SnapshotText(snap), "\n"), "RUNNING_WHILE_INACTIVE") {
		t.Fatalf("p1 lost output produced while inactive:\n%s", strings.Join(pane.SnapshotText(snap), "\n"))
	}
	// Make sure p2 and p3 are still listed in work when we switch back.
	info, err = m.SwitchWorkspace(ctx, s.ID, "work")
	if err != nil {
		t.Fatal(err)
	}
	if active := info.ActivePanes(); len(active) != 2 || active[0].ID != p2.ID || active[1].ID != p3.ID || info.Focused != p3.ID {
		t.Fatalf("work focus/panes not preserved: focused=%q (want %q), panes=%d", info.Focused, p3.ID, len(info.Panes))
	}
}

func TestMuxRestartExitedPaneInHiddenWorkspace(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()
	first := echoSpec()
	s, err := m.Create(ctx, CreateSpec{Cols: 100, Rows: 30, First: &first})
	if err != nil {
		t.Fatal(err)
	}
	dead := s.Panes[0].ID
	if _, err := m.CreateWorkspace(ctx, s.ID, "work"); err != nil {
		t.Fatal(err)
	}
	live, err := m.NewPane(ctx, s.ID, echoSpec())
	if err != nil {
		t.Fatal(err)
	}
	fs.at(0).exit(nil)
	waitFor(t, "hidden pane exit", func() bool {
		in, err := m.Get(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range in.Panes {
			if p.ID == dead {
				return p.Exited
			}
		}
		return false
	})

	// The Console splits the exited pane, closes it and focuses its replacement.
	replacement, err := m.NewPane(ctx, s.ID, PaneSpec{Target: dead, Command: first.Command})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ClosePane(ctx, s.ID, dead); err != nil {
		t.Fatal(err)
	}
	in, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Workspace != "main" || in.Workspace != "work" || in.Focused != live.ID {
		t.Fatalf("replacement in %q, active %q, focus %s", replacement.Workspace, in.Workspace, in.Focused)
	}
	if err := m.Focus(ctx, s.ID, replacement.ID); err != nil {
		t.Fatal(err)
	}
	in, err = m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if in.Workspace != "main" || in.Focused != replacement.ID || len(in.ActivePanes()) != 1 {
		t.Fatalf("after restart: %+v", in)
	}
}

func TestMuxCloseNonEmptyWorkspaceRefused(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()

	s, err := m.Create(ctx, CreateSpec{Name: "app", First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Cannot close the only workspace.
	if _, err := m.CloseWorkspace(ctx, s.ID, "main"); !errors.Is(err, ErrLastWorkspace) {
		t.Fatalf("close last workspace = %v, want ErrLastWorkspace", err)
	}

	if _, err := m.CreateWorkspace(ctx, s.ID, "build"); err != nil {
		t.Fatal(err)
	}
	p2, err := m.NewPane(ctx, s.ID, echoSpec())
	if err != nil {
		t.Fatal(err)
	}

	// Refuses closing non-empty workspace with actionable explanation, without
	// closing or hiding its pane.
	_, err = m.CloseWorkspace(ctx, s.ID, "build")
	if !errors.Is(err, ErrWorkspaceNotEmpty) {
		t.Fatalf("close non-empty = %v, want ErrWorkspaceNotEmpty", err)
	}
	if msg := strings.ToLower(err.Error()); !strings.Contains(msg, "move") || !strings.Contains(msg, "close") {
		t.Fatalf("non-empty close error is not actionable: %q", err.Error())
	}
	if fs.at(1).closeCount() != 0 {
		t.Fatal("refused workspace close killed its pane")
	}

	// Closing p2 empties "build"; now CloseWorkspace succeeds and lands on "main".
	if err := m.ClosePane(ctx, s.ID, p2.ID); err != nil {
		t.Fatal(err)
	}
	info, err := m.CloseWorkspace(ctx, s.ID, "build")
	if err != nil {
		t.Fatalf("close empty build: %v", err)
	}
	if info.Workspace != "main" || len(info.Workspaces) != 1 || len(info.Panes) != 1 {
		t.Fatalf("after closing empty build: %+v", info)
	}
}

func TestMuxMovePaneBetweenWorkspaces(t *testing.T) {
	t.Parallel()
	m, fs := newFakeMux(t)
	ctx := context.Background()

	s, err := m.Create(ctx, CreateSpec{Name: "app", Cols: 100, Rows: 30, First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	p1 := s.Panes[0].ID
	p2, err := m.NewPane(ctx, s.ID, echoSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateWorkspace(ctx, s.ID, "build"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SwitchWorkspace(ctx, s.ID, "main"); err != nil {
		t.Fatal(err)
	}

	// Focus is on p2; move focused pane (pane="") to "build".
	info, err := m.MovePaneToWorkspace(ctx, s.ID, "", "build")
	if err != nil {
		t.Fatalf("move focused pane: %v", err)
	}
	if info.Workspace != "main" || len(info.Panes) != 2 || len(info.ActivePanes()) != 1 || info.ActivePanes()[0].ID != p1 {
		t.Fatalf("source main after move: %+v", info)
	}
	// Source reclaimed full width; moved pane stayed alive.
	if c, r := fs.at(0).size(); c != 100 || r != 30 {
		t.Fatalf("p1 did not reclaim space: %dx%d, want 100x30", c, r)
	}
	if fs.at(1).closeCount() != 0 {
		t.Fatal("moved pane was closed")
	}

	// Switch to build: p2 is there and focused, resized to fill build.
	info, err = m.SwitchWorkspace(ctx, s.ID, "build")
	if err != nil {
		t.Fatal(err)
	}
	if active := info.ActivePanes(); len(active) != 1 || active[0].ID != p2.ID || info.Focused != p2.ID {
		t.Fatalf("build after move: %+v", info)
	}
	if c, r := fs.at(1).size(); c != 100 || r != 30 {
		t.Fatalf("moved p2 size in build = %dx%d, want 100x30", c, r)
	}

	// No-op moving to the workspace it already lives in.
	if _, err := m.MovePaneToWorkspace(ctx, s.ID, p2.ID, "build"); err != nil {
		t.Fatalf("same-workspace move: %v", err)
	}
	// Unknown target workspace or unknown pane fails cleanly.
	if _, err := m.MovePaneToWorkspace(ctx, s.ID, p2.ID, "nope"); !errors.Is(err, ErrNoWorkspace) {
		t.Fatalf("missing target ws = %v, want ErrNoWorkspace", err)
	}
	if _, err := m.MovePaneToWorkspace(ctx, s.ID, "ghost", "main"); !errors.Is(err, ErrNoPane) {
		t.Fatalf("missing pane = %v, want ErrNoPane", err)
	}
}

func TestMuxWorkspaceValidationAndConcurrency(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	ctx := context.Background()

	s, err := m.Create(ctx, CreateSpec{Name: "app", First: &PaneSpec{Command: []string{"agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateWorkspace(ctx, s.ID, "main"); !errors.Is(err, ErrWorkspaceExists) {
		t.Fatalf("duplicate create = %v, want ErrWorkspaceExists", err)
	}
	if _, err := m.CreateWorkspace(ctx, s.ID, "bad\x1bname"); !errors.Is(err, ErrWorkspaceName) {
		t.Fatalf("control char name = %v, want ErrWorkspaceName", err)
	}
	if _, err := m.RenameWorkspace(ctx, s.ID, "main", "   "); !errors.Is(err, ErrWorkspaceName) {
		t.Fatalf("blank rename = %v, want ErrWorkspaceName", err)
	}
	if _, err := m.SwitchWorkspace(ctx, s.ID, "missing"); !errors.Is(err, ErrNoWorkspace) {
		t.Fatalf("switch missing = %v, want ErrNoWorkspace", err)
	}

	if _, err := m.CreateWorkspace(ctx, s.ID, "two"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			names := []string{"main", "two"}
			for j := 0; j < 20; j++ {
				_, _ = m.SwitchWorkspace(ctx, s.ID, names[(n+j)%2])
				_, _ = m.Get(ctx, s.ID)
			}
		}(i)
	}
	wg.Wait()
}

// The target can disappear while Start runs outside the session lock. Reusing
// its name must not let the new pane escape into a different workspace either.
func TestNewPaneLosesWorkspaceDuringStart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var duringStart func()
	m, fs := newFakeMux(t, func(o *Options) {
		start := o.Start
		o.Start = func(cfg pane.Config) (Runner, error) {
			r, err := start(cfg)
			duringStart()
			return r, err
		}
	})
	s, err := m.Create(ctx, CreateSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateWorkspace(ctx, s.ID, "build"); err != nil {
		t.Fatal(err)
	}
	duringStart = func() {
		if _, err := m.CloseWorkspace(ctx, s.ID, "build"); err != nil {
			t.Fatal(err)
		}
		if _, err := m.CreateWorkspace(ctx, s.ID, "build"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.NewPane(ctx, s.ID, echoSpec()); !errors.Is(err, ErrNoWorkspace) {
		t.Errorf("NewPane = %v, want ErrNoWorkspace", err)
	}
	if got := fs.at(0).closeCount(); got != 1 {
		t.Errorf("orphan runner closed %d times, want once", got)
	}
	if in, err := m.Get(ctx, s.ID); err != nil || len(in.Panes) != 0 {
		t.Errorf("replacement workspace got a pane: %+v, %v", in, err)
	}
}
