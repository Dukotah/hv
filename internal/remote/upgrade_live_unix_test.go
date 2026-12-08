//go:build !windows

package remote

// What a CONSOLE experiences when the daemon under it replaces its own process
// image. The daemon's own tests prove the panes survive; this one is about the
// other side of the socket, because a client that survives badly is still a
// user staring at a frozen window believing their agents are gone.
//
// The contract the handoff documents is that attached clients are DROPPED: every
// socket is close-on-exec, so they end at the instant of the exec, and a client
// is cheap to rebuild where a pane is not. "Dropped" is only an acceptable
// answer if it is also a PROMPT and LEGIBLE one — the Manager must say the
// connection went rather than inventing a reason, must not park a caller on a
// dead socket, and a fresh Manager must find the same work waiting. That is the
// difference between a reattach and a loss, and nothing short of a real exec
// under a real client can tell them apart.
//
// Shape: as in internal/daemon's re-exec test, this test binary IS the
// daemon. The exec lands back in the helper, which adopts the handoff.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/testsock"
)

const (
	upgradeHelperEnv   = "HV_TEST_REMOTE_UPGRADE_DAEMON"
	upgradeEndpointEnv = "HV_TEST_REMOTE_UPGRADE_ENDPOINT"
)

// TestRemoteUpgradeDaemonHelper is not a test: it is the daemon the test below
// drives, and the image the exec lands in.
func TestRemoteUpgradeDaemonHelper(t *testing.T) {
	if os.Getenv(upgradeHelperEnv) == "" {
		t.Skip("helper process; driven by TestAConsoleAttachedAcrossADaemonUpgradeCanReattachToTheSameWork")
	}
	mgr, _, _ := session.NewDaemonManager()
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport:        daemon.DefaultTransport(),
		Endpoint:         daemon.Endpoint{Addr: os.Getenv(upgradeEndpointEnv)},
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:          "remote-upgrade-test",
		HandshakeTimeout: 5 * time.Second,
		WriteTimeout:     10 * time.Second,
		Manager:          mgr,
		Upgrader:         daemon.NewUpgrader(daemon.UpgradeConfig{Source: mgr}),
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	_ = srv.Serve(ctx)
	os.Exit(0)
}

// dialManager connects a Manager to the helper, retrying while the endpoint is
// between owners.
func dialManager(t *testing.T, ep daemon.Endpoint, budget time.Duration) (*daemon.Client, *Manager) {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	deadline := time.Now().Add(budget)
	var last error
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cli, err := daemon.Dial(ctx, daemon.ClientOptions{Endpoint: ep, Name: fmt.Sprintf("console-%d", attempt)})
		cancel()
		if err == nil {
			m := New(cli, Options{
				Name: "console", Logger: quiet,
				ResyncSettle: 5 * time.Millisecond, ResyncMaxWait: 100 * time.Millisecond,
			})
			return cli, m
		}
		last = err
		time.Sleep(time.Duration(10+attempt*10) * time.Millisecond)
	}
	t.Fatalf("no daemon answered on %s within %s: %v", ep, budget, last)
	return nil, nil
}

func TestAConsoleAttachedAcrossADaemonUpgradeCanReattachToTheSameWork(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes and execs them")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skipf("no /bin/sh: %v", err)
	}
	ep := daemon.Endpoint{Addr: testsock.Path(t, "d.sock")}

	helper := exec.Command(os.Args[0], "-test.run=^TestRemoteUpgradeDaemonHelper$")
	helper.Env = append(os.Environ(), upgradeHelperEnv+"=1", upgradeEndpointEnv+"="+ep.Addr)
	helper.Stdout, helper.Stderr = os.Stderr, os.Stderr
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper daemon: %v", err)
	}
	daemonPID := helper.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(daemonPID, syscall.SIGKILL)
		_, _ = helper.Process.Wait()
	})

	cli, m := dialManager(t, ep, 30*time.Second)
	before := cli.Hello()
	ctx := context.Background()

	info, err := m.Create(ctx, session.CreateSpec{
		Name: "work", Cols: 60, Rows: 12,
		First: &session.PaneSpec{Command: []string{"/bin/sh", "-c",
			`printf "console-marker\r\n"; sleep 300`}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	paneID := info.Panes[0].ID
	childPID := info.Panes[0].Pid

	// Subscribing is what attaches, which is what makes this a console with
	// something to lose rather than a client that merely called once.
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	_, stop, err := m.Subscribe(sctx, info.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer stop()
	eventually(t, "the pane's output to reach the console's mirror", 15*time.Second, func() bool {
		return strings.Contains(renderOf(t, m, info.ID, paneID), "console-marker")
	})

	uctx, ucancel := context.WithTimeout(ctx, 30*time.Second)
	defer ucancel()
	if _, err := cli.Upgrade(uctx, "console reattach test"); err != nil {
		t.Fatalf("upgrade: %v", err)
	}

	// Half one: the drop is prompt. A console parked on a socket whose peer has
	// exec'd is the failure that looks exactly like lost agents.
	select {
	case <-cli.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("the console's connection never ended; it would hang with a frozen window instead of reattaching")
	}

	// Half two: and it is legible. A keystroke is what a user does next, and it
	// must come back as "the connection went" rather than as "no such session"
	// or "no such pane" — those are how a console comes to tell someone their
	// work is gone when it is running perfectly well, and they are the
	// plausible answers here because the daemon that knew this pane is between
	// images.
	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	defer ccancel()
	err = m.Write(cctx, info.ID, paneID, []byte("x"))
	if !errors.Is(err, ErrDisconnected) {
		t.Fatalf("a keystroke after the upgrade = %v, want ErrDisconnected", err)
	}
	if errors.Is(err, session.ErrNoSession) || errors.Is(err, session.ErrNoPane) {
		t.Fatalf("the console was told its session or pane does not exist (%v); both exist and the agent is running", err)
	}

	// Reading, by contrast, keeps answering from the last known state on
	// purpose: a console repainting in the gap should show the fleet it last
	// saw, not an error. What it must NOT do is forget the session, which would
	// paint an empty window over running work.
	cached, err := m.List(cctx)
	if err != nil {
		t.Fatalf("List after the upgrade = %v; a disconnected console should still repaint what it last knew", err)
	}
	if len(cached) != 1 || cached[0].ID != info.ID {
		t.Fatalf("the dropped console forgot its session: %+v", cached)
	}
	_ = m.Close()

	// Half three: a new console finds the same work. This is what makes the
	// drop acceptable in the first place.
	cli2, m2 := dialManager(t, ep, 30*time.Second)
	t.Cleanup(func() { _ = m2.Close(); _ = cli2.Close() })
	after := cli2.Hello()
	if after.PID != before.PID || !after.StartedAt.After(before.StartedAt) {
		t.Fatalf("this is not the exec'd image (pid %d->%d): the test would be proving nothing about a handoff",
			before.PID, after.PID)
	}

	infos, err := m2.List(context.Background())
	if err != nil {
		t.Fatalf("List on the reattached console: %v", err)
	}
	if len(infos) != 1 || infos[0].ID != info.ID {
		t.Fatalf("the reattached console sees %+v, want the one surviving session %s", infos, info.ID)
	}
	if len(infos[0].Panes) != 1 || infos[0].Panes[0].Pid != childPID {
		t.Fatalf("the pane came back as %+v, want the same agent pid %d", infos[0].Panes, childPID)
	}

	// And its mirror repaints from the daemon's carried grid, which is the
	// console-side proof that the upgrade kept the terminal and not just the
	// process.
	s2ctx, s2cancel := context.WithCancel(context.Background())
	defer s2cancel()
	_, stop2, err := m2.Subscribe(s2ctx, info.ID)
	if err != nil {
		t.Fatalf("Subscribe on the reattached console: %v", err)
	}
	defer stop2()
	eventually(t, "the carried grid to reach the reattached console", 15*time.Second, func() bool {
		return strings.Contains(renderOf(t, m2, info.ID, paneID), "console-marker")
	})

	if err := m2.Kill(context.Background(), info.ID); err != nil {
		t.Errorf("Kill: %v", err)
	}
}
