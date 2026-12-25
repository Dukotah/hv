//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/testsock"
)

// TestKillUnknownSessionIsNotFound is from the v0.4.0 playtest: `hv kill
// <unknown>` said "no sessions" and exited 1. The CLI's exit table gives 3 to
// "no such agent, session or worktree", and the message names what was asked.
func TestKillUnknownSessionIsNotFound(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
	t.Setenv(daemon.InstanceEnv, "")
	ep, err := daemon.DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport: daemon.DefaultTransport(), Endpoint: ep,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "test",
		HandshakeTimeout: 5 * time.Second,
	})
	killed := 0
	srv.Replace(daemon.VerbSessionList, func(context.Context, *daemon.Conn, json.RawMessage) (any, error) {
		return &daemon.SessionListResponse{}, nil
	})
	srv.Replace(daemon.VerbSessionKill, func(context.Context, *daemon.Conn, json.RawMessage) (any, error) {
		killed++
		return &daemon.SessionKillResponse{}, nil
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

	if code := runKill([]string{"nope"}); code != exitNotFound {
		t.Fatalf("hv kill nope exited %d, want %d", code, exitNotFound)
	}
	if killed != 0 {
		t.Fatal("a kill was sent for a session that does not exist")
	}
}

func TestPickSessionNamesTheMissingSession(t *testing.T) {
	_, err := pickSession(nil, "nope")
	if err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("pickSession(nil, nope) = %v; want a message naming nope", err)
	}
}

// TestDaemonErrTextDropsTheProtocolCode is #109: kill-daemon printed
// "bad_request: sessions are still alive; ..." with the wire code in front.
func TestDaemonErrTextDropsTheProtocolCode(t *testing.T) {
	err := fmt.Errorf("shutdown: %w", &daemon.Error{Code: daemon.CodeBadRequest, Message: "sessions are still alive; pass -f (hv kill-daemon -f) to shut down anyway"})
	got := daemonErrText(err)
	if strings.Contains(got, "bad_request") || !strings.Contains(got, "-f") {
		t.Fatalf("daemonErrText = %q", got)
	}
	if got := daemonErrText(errors.New("plain")); got != "plain" {
		t.Fatalf("daemonErrText(plain) = %q", got)
	}
}
