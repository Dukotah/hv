package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

type synthRunner struct {
	backend pane.PaneBackend
	exited  chan struct{}
}

func (r *synthRunner) Backend() pane.PaneBackend   { return r.backend }
func (r *synthRunner) Resize(cols, rows int) error { return r.backend.Resize(cols, rows) }
func (r *synthRunner) Write(b []byte) (int, error) { return len(b), nil }
func (r *synthRunner) Close() error                { return nil }
func (r *synthRunner) Exited() <-chan struct{}     { return r.exited }
func (r *synthRunner) ExitErr() error              { return nil }
func (r *synthRunner) ExitCode() int               { return -1 }
func (r *synthRunner) Pid() int                    { return 4242 }

func newSyntheticMux(t *testing.T) *session.Mux {
	t.Helper()
	m := session.NewWithOptions(session.Options{
		NewBackend: func(cols, rows, _ int) pane.PaneBackend { return pane.NewFake(cols, rows) },
		Start: func(cfg pane.Config) (session.Runner, error) {
			return &synthRunner{backend: cfg.Backend, exited: make(chan struct{})}, nil
		},
	})
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestWorkspaceFeatureAdvertisedOnlyWhenSupported(t *testing.T) {
	ctx := context.Background()

	// Real Mux implements session.Workspacer -> advertises FeatureWorkspaces.
	mux := newSyntheticMux(t)
	_, ep := newTestServer(t, func(s *Server) { RegisterManagerHandlers(s, mux) })
	c, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: "ws-new"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !c.Hello().Has(FeatureWorkspaces) {
		t.Fatalf("daemon with Mux did not advertise %q: %v", FeatureWorkspaces, c.Hello().Features)
	}

	// Legacy fakeManager does not implement session.Workspacer -> omits FeatureWorkspaces.
	legacy := newFakeManager()
	_, lep := newTestServer(t, func(s *Server) { RegisterManagerHandlers(s, legacy) })
	lc, err := Dial(ctx, ClientOptions{Endpoint: lep, Name: "ws-legacy"})
	if err != nil {
		t.Fatal(err)
	}
	defer lc.Close()
	if lc.Hello().Has(FeatureWorkspaces) {
		t.Fatalf("daemon with legacy fakeManager advertised %q: %v", FeatureWorkspaces, lc.Hello().Features)
	}
	_, err = lc.Workspace(ctx, SessionWorkspaceRequest{SessionID: "s1", Op: WorkspaceCreate, Name: "two"})
	var de *Error
	if !errors.As(err, &de) || de.Code != CodeUnimplemented {
		t.Fatalf("legacy daemon Workspace err = %v, want %s", err, CodeUnimplemented)
	}
}

func TestWorkspaceProtocolRoundTripAndErrors(t *testing.T) {
	ctx := context.Background()
	mux := newSyntheticMux(t)
	_, ep := newTestServer(t, func(s *Server) { RegisterManagerHandlers(s, mux) })
	c, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: "ws-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	si, err := c.CreateSession(ctx, SessionCreateRequest{Name: "app", Command: []string{"agent"}, Cols: 100, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	if si.Workspace != "main" || len(si.Workspaces) != 1 || si.Workspaces[0].Panes != 1 {
		t.Fatalf("initial SessionInfo workspaces = %q %+v", si.Workspace, si.Workspaces)
	}
	p1 := si.Panes[0].ID

	// Create workspace "build".
	si, err = c.Workspace(ctx, SessionWorkspaceRequest{SessionID: si.ID, Op: WorkspaceCreate, Name: "build"})
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	if si.Workspace != "build" || len(si.Workspaces) != 2 {
		t.Fatalf("after create: %q %+v", si.Workspace, si.Workspaces)
	}

	// Rename active workspace "build" -> "logs".
	si, err = c.Workspace(ctx, SessionWorkspaceRequest{SessionID: si.ID, Op: WorkspaceRename, Target: "logs"})
	if err != nil {
		t.Fatalf("rename workspace: %v", err)
	}
	if si.Workspace != "logs" || si.Workspaces[1].Name != "logs" {
		t.Fatalf("after rename: %q %+v", si.Workspace, si.Workspaces)
	}

	// Switch back to main, split a second pane, and move it to logs.
	si, err = c.Workspace(ctx, SessionWorkspaceRequest{SessionID: si.ID, Op: WorkspaceSwitch, Name: "main"})
	if err != nil {
		t.Fatalf("switch main: %v", err)
	}
	p2, err := c.CreatePane(ctx, PaneCreateRequest{SessionID: si.ID, Command: []string{"agent"}, SplitFrom: p1, Direction: SplitHorizontal})
	if err != nil {
		t.Fatal(err)
	}
	si, err = c.Workspace(ctx, SessionWorkspaceRequest{SessionID: si.ID, Op: WorkspaceMove, PaneID: p2.ID, Target: "logs"})
	if err != nil {
		t.Fatalf("move pane: %v", err)
	}
	if len(si.Panes) != 2 || si.Panes[0].Workspace != "main" || si.Panes[1].Workspace != "logs" || si.Workspaces[1].Panes != 1 {
		t.Fatalf("after move: panes=%d workspaces=%+v", len(si.Panes), si.Workspaces)
	}

	// Closing non-empty workspace "logs" returns CodeWorkspaceNotEmpty with actionable message.
	_, err = c.Workspace(ctx, SessionWorkspaceRequest{SessionID: si.ID, Op: WorkspaceClose, Name: "logs"})
	var de *Error
	if !errors.As(err, &de) || de.Code != CodeWorkspaceNotEmpty || !strings.Contains(strings.ToLower(de.Message), "move") {
		t.Fatalf("close non-empty err = %v, want workspace_not_empty mentioning move", err)
	}

	// Close p2, then close now-empty workspace "logs".
	if err := c.ClosePane(ctx, si.ID, p2.ID, false); err != nil {
		t.Fatal(err)
	}
	si, err = c.Workspace(ctx, SessionWorkspaceRequest{SessionID: si.ID, Op: WorkspaceClose, Name: "logs"})
	if err != nil {
		t.Fatalf("close empty logs: %v", err)
	}
	if len(si.Workspaces) != 1 || si.Workspace != "main" {
		t.Fatalf("after close logs: %q %+v", si.Workspace, si.Workspaces)
	}
}

func TestSessionInfoWorkspacesIsAdditive(t *testing.T) {
	type oldSessionInfo struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Workspace string `json:"workspace,omitempty"`
	}
	b, err := json.Marshal(SessionInfo{
		ID:        "s1",
		Name:      "app",
		Workspace: "main",
		Workspaces: []WorkspaceInfo{
			{Name: "main", Panes: 2},
			{Name: "build", Panes: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var old oldSessionInfo
	if err := json.Unmarshal(b, &old); err != nil || old.Workspace != "main" {
		t.Fatalf("older client could not decode SessionInfo with workspaces: %+v, %v", old, err)
	}

	b, _ = json.Marshal(oldSessionInfo{ID: "s1", Name: "app", Workspace: "main"})
	var neu SessionInfo
	if err := json.Unmarshal(b, &neu); err != nil || len(neu.Workspaces) != 0 {
		t.Fatalf("new client misread legacy SessionInfo: %+v, %v", neu, err)
	}
}
