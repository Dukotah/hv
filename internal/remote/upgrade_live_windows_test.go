//go:build windows

package remote

// The Windows `hv upgrade`, end to end, with real processes: a daemon owning a
// live stand-in agent (cmd.exe in a ConPTY) hands it to a successor daemon
// process, and a console reattaches to the successor. What has to be true
// afterwards is everything a user would check by hand: the agent is the same
// process, its screen came with it, it still takes input and answers, and a
// resize still reaches it. And the daemon's pid CHANGED, which on Windows is
// the proof that the code was actually replaced.
//
// Shape: as in the Unix test, this test binary IS the daemon. The successor is
// started from os.Args, so it lands back in the helper below, which adopts.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
)

const (
	winUpgradeHelperEnv   = "HV_TEST_REMOTE_WIN_UPGRADE_DAEMON"
	winUpgradeEndpointEnv = "HV_TEST_REMOTE_WIN_UPGRADE_ENDPOINT"
)

// TestRemoteWinUpgradeDaemonHelper is not a test: it is the daemon the test
// below drives, in both its old and its new process.
func TestRemoteWinUpgradeDaemonHelper(t *testing.T) {
	if os.Getenv(winUpgradeHelperEnv) == "" {
		t.Skip("helper process; driven by TestWindowsUpgradeHandsALiveAgentToANewDaemon")
	}
	mgr, _, err := session.NewDaemonManager()
	if err != nil {
		// Including ErrHandoffAbandoned: leave without closing anything.
		os.Exit(3)
	}
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport:        daemon.DefaultTransport(),
		Endpoint:         daemon.Endpoint{Addr: os.Getenv(winUpgradeEndpointEnv)},
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:          "win-upgrade-test",
		HandshakeTimeout: 5 * time.Second,
		WriteTimeout:     10 * time.Second,
		Manager:          mgr,
		Upgrader:         daemon.NewUpgrader(daemon.UpgradeConfig{Source: mgr}),
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	_ = srv.Serve(ctx)
	_ = mgr.Close()
	os.Exit(0)
}

var modeConColumns = regexp.MustCompile(`Columns:\s+(\d+)`)

func TestWindowsUpgradeHandsALiveAgentToANewDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns daemons and a ConPTY agent")
	}
	ep := testEndpoint(t)

	helper := exec.Command(os.Args[0], "-test.run=^TestRemoteWinUpgradeDaemonHelper$")
	helper.Env = append(os.Environ(), winUpgradeHelperEnv+"=1", winUpgradeEndpointEnv+"="+ep.Addr)
	helper.Stdout, helper.Stderr = os.Stderr, os.Stderr
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper daemon: %v", err)
	}
	// Whichever daemon is alive at the end, and the agent, are killed.
	var pids []int
	t.Cleanup(func() {
		for _, pid := range pids {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
		_ = helper.Process.Kill()
		_, _ = helper.Process.Wait()
	})

	cli, m := dialManager(t, ep, 60*time.Second)
	before := cli.Hello()
	ctx := context.Background()

	info, err := m.Create(ctx, session.CreateSpec{
		Name: "work", Cols: 80, Rows: 24,
		First: &session.PaneSpec{Command: []string{`C:\Windows\System32\cmd.exe`, "/k", "echo BEFORE-%OS%"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	paneID := info.Panes[0].ID
	agentPID := info.Panes[0].Pid
	pids = append(pids, agentPID)

	sctx, scancel := context.WithCancel(ctx)
	_, stop, err := m.Subscribe(sctx, info.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	eventually(t, "the agent's first output", 30*time.Second, func() bool {
		return strings.Contains(renderOf(t, m, info.ID, paneID), "BEFORE-Windows_NT")
	})

	uctx, ucancel := context.WithTimeout(ctx, 90*time.Second)
	defer ucancel()
	resp, err := cli.Upgrade(uctx, "windows handoff test")
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if !resp.NewProcess {
		t.Fatal("a Windows upgrade did not say the pid would change; a client would report a successful handoff as a lost daemon")
	}
	select {
	case <-cli.Done():
	case <-time.After(90 * time.Second):
		t.Fatal("the old daemon never let go of its connection: the handoff did not complete")
	}
	stop()
	scancel()
	_ = m.Close()

	cli2, m2 := dialManager(t, ep, 60*time.Second)
	t.Cleanup(func() { _ = m2.Close(); _ = cli2.Close() })
	after := cli2.Hello()
	pids = append(pids, after.PID)
	if after.PID == before.PID || !after.StartedAt.After(before.StartedAt) {
		t.Fatalf("the daemon answering is not a successor (pid %d -> %d, started %s -> %s)",
			before.PID, after.PID, before.StartedAt, after.StartedAt)
	}
	if alivePID(before.PID) {
		t.Errorf("the old daemon (pid %d) is still running after handing over", before.PID)
	}

	infos, err := m2.List(ctx)
	if err != nil {
		t.Fatalf("List on the successor: %v", err)
	}
	if len(infos) != 1 || infos[0].ID != info.ID || len(infos[0].Panes) != 1 {
		t.Fatalf("the successor serves %+v, want the one session %s with its pane", infos, info.ID)
	}
	if got := infos[0].Panes[0]; got.Pid != agentPID || got.Exited {
		t.Fatalf("the pane came back as %+v, want the same live agent pid %d", got, agentPID)
	}
	if !alivePID(agentPID) {
		t.Fatalf("the agent (pid %d) did not survive the upgrade", agentPID)
	}

	s2ctx, s2cancel := context.WithCancel(ctx)
	defer s2cancel()
	_, stop2, err := m2.Subscribe(s2ctx, info.ID)
	if err != nil {
		t.Fatalf("Subscribe on the successor: %v", err)
	}
	defer stop2()

	// The screen came with it.
	eventually(t, "the carried screen on the successor", 30*time.Second, func() bool {
		return strings.Contains(renderOf(t, m2, info.ID, paneID), "BEFORE-Windows_NT")
	})

	// Input reaches the same agent, and its output reaches the new daemon.
	// %OS% expands only if cmd RUNS the line, so the echo of the typed text
	// cannot satisfy this by itself.
	if err := m2.Write(ctx, info.ID, paneID, []byte("echo AFTER-%OS%\r")); err != nil {
		t.Fatalf("Write after the upgrade: %v", err)
	}
	eventually(t, "the agent to answer input after the upgrade", 30*time.Second, func() bool {
		return strings.Contains(renderOf(t, m2, info.ID, paneID), "AFTER-Windows_NT")
	})

	// A resize reaches the console the successor does not hold an HPCON for.
	if err := m2.Resize(ctx, info.ID, "console", 100, 30); err != nil {
		t.Fatalf("Resize after the upgrade: %v", err)
	}
	var cols int
	eventually(t, "the resize to reach the pane", 30*time.Second, func() bool {
		l, err := m2.List(ctx)
		if err != nil || len(l) != 1 || len(l[0].Panes) != 1 {
			return false
		}
		cols = l[0].Panes[0].Cols
		return cols != 80
	})
	if err := m2.Write(ctx, info.ID, paneID, []byte("cls\rmode con\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	eventually(t, "`mode con` to report the new width", 30*time.Second, func() bool {
		mm := modeConColumns.FindStringSubmatch(renderOf(t, m2, info.ID, paneID))
		return mm != nil && mm[1] == strconv.Itoa(cols)
	})

	if err := m2.Kill(ctx, info.ID); err != nil {
		t.Errorf("Kill: %v", err)
	}
}

// alivePID reports whether pid is a running process, by asking Windows
// whether a SYNCHRONIZE handle to it is already signalled.
func alivePID(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)) //nolint:gosec // a pid
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}
