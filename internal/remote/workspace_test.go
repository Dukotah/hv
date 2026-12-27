package remote

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

func TestOlderDaemonNeverSentWorkspaceVerb(t *testing.T) {
	fx := newFixture(t, 80, 24)
	ctx := context.Background()

	if fx.m.SupportsWorkspaces() {
		t.Fatal("older fakeDaemon without FeatureWorkspaces reported SupportsWorkspaces() == true")
	}

	for name, fn := range map[string]func() error{
		"create": func() error { _, err := fx.m.CreateWorkspace(ctx, testSession, "build"); return err },
		"rename": func() error { _, err := fx.m.RenameWorkspace(ctx, testSession, "main", "code"); return err },
		"switch": func() error { _, err := fx.m.SwitchWorkspace(ctx, testSession, "build"); return err },
		"close":  func() error { _, err := fx.m.CloseWorkspace(ctx, testSession, "build"); return err },
		"move":   func() error { _, err := fx.m.MovePaneToWorkspace(ctx, testSession, testPane, "build"); return err },
	} {
		if err := fn(); !errors.Is(err, ErrNoWorkspaces) {
			t.Errorf("%s on older daemon = %v, want ErrNoWorkspaces", name, err)
		}
	}
	if n := fx.f.callCount(daemon.VerbSessionWorkspace); n != 0 {
		t.Fatalf("sent %d %s calls to an older daemon; want 0", n, daemon.VerbSessionWorkspace)
	}
}

type wsSynthRunner struct {
	mu      sync.Mutex
	backend pane.PaneBackend
	cols    int
	rows    int
	exited  chan struct{}
}

func (r *wsSynthRunner) Backend() pane.PaneBackend { return r.backend }
func (r *wsSynthRunner) Resize(cols, rows int) error {
	r.mu.Lock()
	r.cols, r.rows = cols, rows
	r.mu.Unlock()
	return r.backend.Resize(cols, rows)
}
func (r *wsSynthRunner) Write(b []byte) (int, error) { return len(b), nil }
func (r *wsSynthRunner) Close() error                { return nil }
func (r *wsSynthRunner) Exited() <-chan struct{}     { return r.exited }
func (r *wsSynthRunner) ExitErr() error              { return nil }
func (r *wsSynthRunner) ExitCode() int               { return -1 }
func (r *wsSynthRunner) Pid() int                    { return 4242 }
func (r *wsSynthRunner) size() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cols, r.rows
}
func (r *wsSynthRunner) emit(s string) { _, _ = r.backend.Write([]byte(s)) }

func TestRemoteWorkspacesKeepInactiveScreensCurrent(t *testing.T) {
	var (
		mu      sync.Mutex
		runners []*wsSynthRunner
	)
	mux := session.NewWithOptions(session.Options{
		NewBackend: func(cols, rows, scrollback int) pane.PaneBackend {
			return pane.NewVT(cols, rows, scrollback)
		},
		Start: func(cfg pane.Config) (session.Runner, error) {
			r := &wsSynthRunner{
				backend: cfg.Backend,
				cols:    cfg.Cols,
				rows:    cfg.Rows,
				exited:  make(chan struct{}),
			}
			mu.Lock()
			runners = append(runners, r)
			mu.Unlock()
			return r, nil
		},
	})
	t.Cleanup(func() { _ = mux.Close() })

	ep := testEndpoint(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport:        daemon.DefaultTransport(),
		Endpoint:         ep,
		Logger:           quiet,
		Version:          "ws-test",
		HandshakeTimeout: 5 * time.Second,
		WriteTimeout:     10 * time.Second,
		Manager:          mux,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen: %v", err)
	}
	sctx, scancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(sctx) }()
	t.Cleanup(func() {
		shctx, shcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shcancel()
		_ = srv.Shutdown(shctx)
		scancel()
		<-done
	})

	cli, err := dialFake(t, ep)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	m := New(cli, Options{
		Name:          "ws-remote-test",
		Logger:        quiet,
		ResyncSettle:  5 * time.Millisecond,
		ResyncMaxWait: 100 * time.Millisecond,
	})
	t.Cleanup(func() { _ = m.Close() })

	if !m.SupportsWorkspaces() {
		t.Fatal("new daemon reported SupportsWorkspaces() == false")
	}

	ctx := context.Background()
	si, err := m.Create(ctx, session.CreateSpec{
		Name: "app", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{"agent"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p1 := si.Panes[0].ID

	// An error's meaning must be independent of the user's workspace name.
	if _, err := m.CloseWorkspace(ctx, si.ID, "main"); !errors.Is(err, session.ErrLastWorkspace) {
		t.Fatalf("close last workspace = %v, want ErrLastWorkspace", err)
	}
	if _, err := m.SwitchWorkspace(ctx, si.ID, "missing"); !errors.Is(err, session.ErrNoWorkspace) {
		t.Fatalf("switch to missing workspace = %v, want ErrNoWorkspace", err)
	}
	if _, err := m.CreateWorkspace(ctx, si.ID, "bad\u009bname"); !errors.Is(err, session.ErrWorkspaceName) {
		t.Fatalf("invalid workspace = %v, want ErrWorkspaceName", err)
	}

	// Subscribe so live events flow (as the Console does), and seed p1's mirror.
	_, cancelSub, err := m.Subscribe(ctx, si.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelSub()
	if _, ok := m.Backend(si.ID, p1); !ok {
		t.Fatal("no backend for p1")
	}

	// Create workspace "build" and start p2 in it.
	info, err := m.CreateWorkspace(ctx, si.ID, "build")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if info.Workspace != "build" || len(info.Workspaces) != 2 {
		t.Fatalf("after create: %+v", info)
	}
	p2, err := m.NewPane(ctx, si.ID, session.PaneSpec{Command: []string{"agent"}})
	if err != nil {
		t.Fatal(err)
	}

	// While "build" is active, p1 (in inactive "main") emits new output and
	// keeps its size when client resizes "build".
	if err := m.Resize(ctx, si.ID, "c1", 100, 26); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	r1, r2 := runners[0], runners[1]
	mu.Unlock()
	if c, r := r1.size(); c != 80 || r != 24 {
		t.Fatalf("inactive p1 resized to %dx%d, want 80x24", c, r)
	}
	r1.emit("LIVE_WHILE_INACTIVE")
	r2.emit("BUILD_SCREEN")

	// Switch back to "main": p1 resizes to 100x26 and its remote mirror shows
	// LIVE_WHILE_INACTIVE (no stale screen).
	info, err = m.SwitchWorkspace(ctx, si.ID, "main")
	if err != nil {
		t.Fatalf("SwitchWorkspace(main): %v", err)
	}
	if info.Workspace != "main" || info.Focused != p1 {
		t.Fatalf("after switch back: %+v", info)
	}
	eventually(t, "p1 mirror to show live output produced while inactive", 2*time.Second, func() bool {
		return strings.Contains(renderOf(t, m, si.ID, p1), "LIVE_WHILE_INACTIVE")
	})

	// Refusing close on non-empty "build" surfaces ErrWorkspaceNotEmpty.
	if _, err := m.CloseWorkspace(ctx, si.ID, "build"); !errors.Is(err, session.ErrWorkspaceNotEmpty) {
		t.Fatalf("close non-empty build = %v, want ErrWorkspaceNotEmpty", err)
	}

	// A name can contain the same words as an unrelated error message.
	if _, err := m.RenameWorkspace(ctx, si.ID, "build", "still has"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateWorkspace(ctx, si.ID, "still has"); !errors.Is(err, session.ErrWorkspaceExists) {
		t.Fatalf("duplicate name = %v, want ErrWorkspaceExists", err)
	}
	if _, err := m.RenameWorkspace(ctx, si.ID, "still has", "build"); err != nil {
		t.Fatal(err)
	}

	// Move p1 to "build", then switch to "build" and verify both panes exist.
	info, err = m.MovePaneToWorkspace(ctx, si.ID, p1, "build")
	if err != nil {
		t.Fatalf("MovePaneToWorkspace: %v", err)
	}
	if len(info.Panes) != 2 || len(info.ActivePanes()) != 0 || info.Workspaces[1].Panes != 2 {
		t.Fatalf("after move to build: panes=%d ws=%+v", len(info.Panes), info.Workspaces)
	}
	// Close now-empty "main" and rename "build" to "ops".
	info, err = m.CloseWorkspace(ctx, si.ID, "main")
	if err != nil {
		t.Fatalf("CloseWorkspace(main): %v", err)
	}
	info, err = m.RenameWorkspace(ctx, si.ID, "build", "ops")
	if err != nil {
		t.Fatalf("RenameWorkspace: %v", err)
	}
	if info.Workspace != "ops" || len(info.Workspaces) != 1 || info.Workspaces[0].Panes != 2 {
		t.Fatalf("final state = %+v", info)
	}
	_ = p2
}
