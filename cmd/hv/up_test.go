//go:build !windows

package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/testsock"
	"github.com/Dukotah/hv/internal/up"
)

// upDaemon runs a real daemon (the shipping Manager and handlers) on the
// endpoint hv's commands dial, inside a private temp dir.
func upDaemon(t *testing.T) session.Manager {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
	t.Setenv(daemon.InstanceEnv, "")
	ep, err := daemon.DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.New()
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport: daemon.DefaultTransport(), Endpoint: ep,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "test",
		Manager: mgr, HandshakeTimeout: 5 * time.Second,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx); close(done) }()
	t.Cleanup(func() {
		if list, err := mgr.List(context.Background()); err == nil {
			for _, in := range list {
				_ = mgr.Kill(context.Background(), in.ID)
			}
		}
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		<-done
		_ = mgr.Close()
	})
	return mgr
}

func sessionsByName(t *testing.T, m session.Manager) map[string]session.Info {
	t.Helper()
	list, err := m.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]session.Info{}
	for _, in := range list {
		if _, dup := out[in.Name]; dup {
			t.Fatalf("two sessions called %s", in.Name)
		}
		out[in.Name] = in
	}
	return out
}

// TestUpThenDown is hv up end to end against a real daemon: the first run
// starts every session in its layout, a second run starts nothing, and hv
// down stops exactly what the file started, leaving the session a person
// started under a name the file also uses.
func TestUpThenDown(t *testing.T) {
	mgr := upDaemon(t)
	t.Setenv("HV_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	dir := t.TempDir()
	for _, d := range []string{"api", "web"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "hv.json")
	if err := os.WriteFile(file, []byte(`{"sessions": [
	  {"name": "api", "layout": {"split": "columns", "ratio": 0.7, "panes": [
	    {"command": ["sleep", "600"], "dir": "api"},
	    {"command": ["sleep", "601"], "dir": "api", "focus": true}
	  ]}},
	  {"name": "web", "layout": {"command": ["sleep", "602"], "dir": "web"}},
	  {"name": "mine", "layout": {"command": ["sleep", "603"]}}
	]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// A person's session, under a name the file uses.
	if _, err := mgr.Create(context.Background(), session.CreateSpec{Name: "mine", First: &session.PaneSpec{Command: []string{"sleep", "604"}, Dir: dir}}); err != nil {
		t.Fatal(err)
	}

	if code := runUp([]string{"-dry-run", "-f", file}); code != 0 {
		t.Fatalf("hv up -dry-run exited %d", code)
	}
	if got := sessionsByName(t, mgr); len(got) != 1 {
		t.Fatalf("a dry run started something: %v", got)
	}

	if code := runUp([]string{"-d", "-f", file}); code != 0 {
		t.Fatalf("hv up exited %d", code)
	}
	got := sessionsByName(t, mgr)
	if len(got) != 3 {
		t.Fatalf("%d sessions after hv up, want 3: %v", len(got), got)
	}
	origin := up.Origin(file)
	api := got["api"]
	if api.Origin != origin || len(api.Panes) != 2 {
		t.Fatalf("api = %+v", api)
	}
	for _, p := range api.Panes {
		if p.Dir != filepath.Join(dir, "api") {
			t.Errorf("an api pane runs in %s", p.Dir)
		}
	}
	if api.Focused != api.Panes[1].ID {
		t.Errorf("focus is on %s, want the second pane %s", api.Focused, api.Panes[1].ID)
	}
	if got["web"].Origin != origin {
		t.Errorf("web origin = %q", got["web"].Origin)
	}
	if got["mine"].Origin != "" {
		t.Errorf("hv up relabelled a person's session: %q", got["mine"].Origin)
	}

	// Idempotent: nothing new.
	if code := runUp([]string{"-d", file}); code != 0 {
		t.Fatalf("second hv up exited %d", code)
	}
	again := sessionsByName(t, mgr)
	if len(again) != 3 || again["api"].ID != api.ID || again["web"].ID != got["web"].ID {
		t.Fatalf("a second hv up changed what runs: %v", again)
	}

	// Without -y and without a terminal, hv down asks, and so stops nothing.
	if code := runDown([]string{"-f", file}); code != exitUsage {
		t.Fatalf("hv down without -y exited %d, want %d", code, exitUsage)
	}
	if len(sessionsByName(t, mgr)) != 3 {
		t.Fatal("hv down stopped something without asking")
	}
	if code := runDown([]string{"-y", "-f", file}); code != 0 {
		t.Fatalf("hv down exited %d", code)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		left := sessionsByName(t, mgr)
		if len(left) == 1 {
			if _, ok := left["mine"]; !ok {
				t.Fatalf("hv down left %v, want only the person's session", left)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after hv down: %v", left)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// And up again brings them back.
	if code := runUp([]string{"-d", "-f", file}); code != 0 {
		t.Fatalf("hv up after down exited %d", code)
	}
	if n := len(sessionsByName(t, mgr)); n != 3 {
		t.Fatalf("%d sessions after up, down, up; want 3", n)
	}
}

// A file with a missing folder starts nothing.
func TestUpStartsNothingWhenAFolderIsMissing(t *testing.T) {
	mgr := upDaemon(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "hv.json")
	if err := os.WriteFile(file, []byte(`{"sessions": [
	  {"name": "ok", "layout": {"command": ["sleep", "600"]}},
	  {"name": "bad", "layout": {"command": ["sleep", "600"], "dir": "gone"}}
	]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := runUp([]string{"-d", "-f", file}); code != exitUsage {
		t.Fatalf("hv up exited %d, want %d", code, exitUsage)
	}
	if got := sessionsByName(t, mgr); len(got) != 0 {
		t.Fatalf("started %v despite a missing folder", got)
	}
}

func TestUpInitWritesAFileUpReads(t *testing.T) {
	mgr := upDaemon(t)
	dir := t.TempDir()
	if _, err := mgr.Create(context.Background(), session.CreateSpec{Name: "solo", First: &session.PaneSpec{Command: []string{"sleep", "600"}, Dir: dir}}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "hv.json")
	if code := runUp([]string{"-init", "-f", file}); code != 0 {
		t.Fatalf("hv up -init exited %d", code)
	}
	if code := runUp([]string{"-init", "-f", file}); code == 0 {
		t.Fatal("hv up -init overwrote a file")
	}
	f, err := up.Load("hv.json", file)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Sessions) != 1 || f.Sessions[0].Name != "solo" || f.Sessions[0].Panes()[0].Dir != "." {
		raw, _ := os.ReadFile(file)
		t.Fatalf("starter:\n%s", raw)
	}
}
