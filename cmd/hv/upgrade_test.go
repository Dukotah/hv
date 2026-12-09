//go:build !windows

package main

// These tests are about one claim `hv upgrade` makes to a user: that what it
// printed is what happened to their agents. They model the daemon rather than
// run one, because the thing under test is the command's reasoning about an
// endpoint whose owner changes underneath it, and the one arrangement that can
// make that reasoning wrong — the pre-exec image still answering — is a timing
// window a real daemon offers for only a few milliseconds.
//
// The model is two Servers on one endpoint path: the first is the image that
// accepts the request and keeps answering for a moment; the second is the image
// the exec lands in, reporting the SAME pid and a LATER start time, which is
// what an in-place re-exec looks like from outside.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/testsock"
)

// fakeDaemonPID is the pid both images report. It is not this process's pid on
// purpose: the command must compare what the daemon TELLS it, and a test that
// used the real pid could pass while reading os.Getpid() instead.
const fakeDaemonPID = 424242

type fakeImage struct {
	srv  *daemon.Server
	done chan error
	once sync.Once
}

// startFakeImage brings up a daemon that answers hello with the given identity
// and accepts an upgrade by running after() once the request is answered.
func startFakeImage(t *testing.T, pid int, started time.Time, sessions int, after func()) *fakeImage {
	t.Helper()
	ep, err := daemon.DefaultEndpoint()
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport:        daemon.DefaultTransport(),
		Endpoint:         ep,
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:          "fake",
		HandshakeTimeout: 5 * time.Second,
	})
	srv.Replace(daemon.VerbHello, func(context.Context, *daemon.Conn, json.RawMessage) (any, error) {
		return &daemon.HelloResponse{
			Proto: daemon.ProtoVersion, ServerVersion: "fake", PID: pid, StartedAt: started,
		}, nil
	})
	srv.Replace(daemon.VerbDaemonUpgrade, func(context.Context, *daemon.Conn, json.RawMessage) (any, error) {
		if after != nil {
			go after()
		}
		return &daemon.DaemonUpgradeResponse{Accepted: true, PID: pid, Sessions: sessions}, nil
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen: %v", err)
	}
	img := &fakeImage{srv: srv, done: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { img.done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		img.stop()
		cancel()
	})
	return img
}

// stop is called both by the test's own handover and by cleanup, so it runs
// once: the second wait on a one-shot channel would otherwise block until its
// ceiling and make these tests look slow for no reason.
func (f *fakeImage) stop() {
	f.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = f.srv.Shutdown(ctx)
		select {
		case <-f.done:
		case <-time.After(3 * time.Second):
		}
	})
}

// runUpgrade runs the command with the daemon endpoint pointed at a scratch
// directory, and returns its exit code and everything it told the user.
func runUpgrade(t *testing.T, args ...string) (int, string) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	realOut, realErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, outW
	text := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(outR)
		text <- string(b)
	}()

	code := runDaemonUpgrade(args)

	os.Stdout, os.Stderr = realOut, realErr
	_ = outW.Close()
	said := <-text
	_ = outR.Close()
	t.Logf("hv upgrade said (exit %d):\n%s", code, said)
	return code, said
}

// An in-place upgrade is reported as the success it is.
//
// The daemon answers the upgrade request BEFORE it execs, so for a few
// milliseconds afterwards the process on that socket is still the old image:
// same pid, same start time. A command that dials once in that window and
// believes the answer tells the user their upgrade may not have happened —
// about an upgrade that is seconds from completing perfectly. That is the worst
// kind of wrong, because the user goes looking for agents that are fine, and
// the next time this command reports a real loss they have been taught to
// discount it.
func TestUpgradeWaitsForTheOldImageToGoBeforeJudgingWhoAnswered(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
	oldStart := time.Now().Add(-time.Minute)
	newStart := time.Now()

	swap := make(chan struct{})
	var first *fakeImage
	first = startFakeImage(t, fakeDaemonPID, oldStart, 1, func() {
		// The old image keeps answering for a while, exactly as a daemon does
		// between answering the request and reaching the exec.
		time.Sleep(200 * time.Millisecond)
		first.stop()
		startFakeImage(t, fakeDaemonPID, newStart, 1, nil)
		close(swap)
	})

	code, said := runUpgrade(t)
	<-swap
	if code != 0 {
		t.Fatalf("exit %d, want 0: a completed in-place upgrade was reported as a problem\n%s", code, said)
	}
	if !strings.Contains(said, "upgraded in place") {
		t.Errorf("the user was not told the upgrade worked:\n%s", said)
	}
	if strings.Contains(said, "may not have re-exec") {
		t.Errorf("the command cried wolf about a successful upgrade:\n%s", said)
	}
}

// Losing every agent is still reported as losing every agent.
//
// This is the case the pid comparison exists for, and the one that must survive
// any fix to the case above: if a DIFFERENT process is serving the endpoint
// afterwards, the daemon that owned the panes is gone and so are they. "The
// daemon answered" must never be allowed to stand in for "your work survived".
func TestUpgradeReportsTheAgentsAsLostWhenADifferentDaemonAnswers(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
	var first *fakeImage
	first = startFakeImage(t, fakeDaemonPID, time.Now().Add(-time.Minute), 2, func() {
		time.Sleep(100 * time.Millisecond)
		first.stop()
		// A different pid: whatever this is, it did not inherit the panes.
		startFakeImage(t, fakeDaemonPID+1, time.Now(), 0, nil)
	})

	code, said := runUpgrade(t)
	if code == 0 {
		t.Fatalf("exit 0: a daemon that lost every pane was reported as a success\n%s", said)
	}
	if !strings.Contains(said, "did not survive") {
		t.Errorf("the user was not told their panes are gone:\n%s", said)
	}
}

// A refused upgrade is reported as "nothing happened", not as a loss.
//
// When the daemon cannot exec it aborts the handoff and goes back to serving, so
// the panes are exactly where they were. The user needs to know the upgrade did
// not take AND that their agents are untouched; being told only the first half
// invites them to go hunting, and being told nothing invites them to believe
// they are running new code when they are not.
func TestUpgradeSaysThePanesAreUntouchedWhenTheDaemonNeverReexecs(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
	// Accepts the request and then simply carries on, which is what the abort
	// path leaves behind.
	startFakeImage(t, fakeDaemonPID, time.Now().Add(-time.Minute), 1, nil)

	code, said := runUpgrade(t, "-timeout", "300ms")
	if code == 0 {
		t.Fatalf("exit 0: an upgrade that never happened was reported as a success\n%s", said)
	}
	if !strings.Contains(said, "never re-exec") {
		t.Errorf("the user was not told the upgrade did not happen:\n%s", said)
	}
	if !strings.Contains(said, "still serving your panes") {
		t.Errorf("the user was not told their panes are still running:\n%s", said)
	}
}
