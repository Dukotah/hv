//go:build !windows

package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/testsock"
)

// Every process that runs the Console notifies the user itself, so its
// handshake must say so: the daemon then stays quiet. `hv attach` once dialled
// like a script, and an agent finishing put up two toasts — one from the
// daemon, one from the Console — found playtesting real agents on Windows.
func TestTheConsoleDialTellsTheDaemonItNotifies(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
	t.Cleanup(func() { consoleNotifies = false })
	consoleNotifies = false

	ep, err := daemon.DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport: daemon.DefaultTransport(), Endpoint: ep,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "test",
		HandshakeTimeout: 5 * time.Second,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	script, err := dialDaemon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer script.Close()
	if waitNotifying(srv, 300*time.Millisecond) {
		t.Fatal("a plain dial (hv ls, hv send) claimed to notify")
	}

	console, err := dialConsole(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	if !waitNotifying(srv, 3*time.Second) {
		t.Fatal("the Console's dial did not tell the daemon it notifies: both would put up a toast")
	}
}

func waitNotifying(srv *daemon.Server, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if srv.NotifyingClient() {
			return true
		}
	}
	return false
}
