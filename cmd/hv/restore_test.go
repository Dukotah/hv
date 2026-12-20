//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/testsock"
)

// TestRestoreStartsAnAgentAtTheSizeItHad is #38 end to end through `hv
// restore`, which `hv restart` also runs: an agent saved at 110x32 is asked
// for at 110x32, not at whatever the restoring command's terminal measures,
// which under `hv restart` from a script is nothing and became 80 columns. An
// entry from an older roster, with no size, still gets the terminal's guess.
func TestRestoreStartsAnAgentAtTheSizeItHad(t *testing.T) {
	guessC, guessR := terminalSize(0, 0)
	cases := []struct {
		name               string
		cols, rows         int
		wantCols, wantRows int
	}{
		{"recorded size", 110, 32, 110, 32},
		{"no size recorded", 0, 0, guessC, guessR},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
			t.Setenv(roster.DirEnv, t.TempDir())
			t.Setenv(daemon.InstanceEnv, "")

			dir := t.TempDir()
			// Saved and rotated as a daemon does across a restart.
			if err := roster.Save(roster.FromDaemon([]daemon.SessionInfo{{ID: "s1", Name: "api", Panes: []daemon.PaneInfo{
				{ID: "p1", Command: []string{"sleep", "600"}, CWD: dir, Cols: c.cols, Rows: c.rows},
			}}})); err != nil {
				t.Fatal(err)
			}
			if n, err := roster.Rotate(); err != nil || n != 1 {
				t.Fatalf("Rotate = %d, %v", n, err)
			}

			var (
				mu   sync.Mutex
				reqs []daemon.SessionCreateRequest
			)
			ep, err := daemon.DefaultEndpoint()
			if err != nil {
				t.Fatal(err)
			}
			srv := daemon.NewServer(daemon.ServerOptions{
				Transport: daemon.DefaultTransport(), Endpoint: ep,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "test",
				HandshakeTimeout: 5 * time.Second,
			})
			srv.Replace(daemon.VerbSessionList, func(context.Context, *daemon.Conn, json.RawMessage) (any, error) {
				return &daemon.SessionListResponse{}, nil
			})
			srv.Replace(daemon.VerbSessionCreate, func(_ context.Context, _ *daemon.Conn, raw json.RawMessage) (any, error) {
				var req daemon.SessionCreateRequest
				if err := json.Unmarshal(raw, &req); err != nil {
					return nil, err
				}
				mu.Lock()
				reqs = append(reqs, req)
				mu.Unlock()
				return &daemon.SessionCreateResponse{Session: daemon.SessionInfo{ID: "s-new", Name: req.Name}}, nil
			})
			if err := srv.Listen(context.Background()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = srv.Serve(ctx); close(done) }()
			t.Cleanup(func() {
				sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer scancel()
				_ = srv.Shutdown(sctx)
				cancel()
				<-done
			})

			if code := runRestore(nil); code != 0 {
				t.Fatalf("hv restore exited %d", code)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(reqs) != 1 {
				t.Fatalf("session.create was called %d times, want 1", len(reqs))
			}
			if got := reqs[0]; got.Cols != c.wantCols || got.Rows != c.wantRows {
				t.Fatalf("the agent was started at %dx%d, want %dx%d", got.Cols, got.Rows, c.wantCols, c.wantRows)
			}
		})
	}
}
