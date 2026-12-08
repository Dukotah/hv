//go:build !windows

package daemon

// This file holds the only test that actually proves the lane's claim, because
// the claim is about a process. Nothing short of a real daemon, with a real
// child in a real PTY, really exec'd, can distinguish "your agent kept running"
// from "your agent was restarted" — and those are the two things the whole
// mechanism exists to tell apart.
//
// The proof is the child's identity: its pid AND its /proc start time, both
// unchanged across the upgrade, with its grid still readable and its terminal
// still live afterwards. A respawn would change the pid; a recycled pid would
// change the start time.
//
// Shape: this test binary IS the daemon. The outer test spawns itself with
// -test.run=TestReexecDaemonHelper, which brings up a real Server over a real
// unix socket with a real session.Mux; the upgrade then execs that same test
// binary again with the same arguments, so the SECOND image is also the helper
// and adopts the handoff. That is the honest arrangement: no fake exec, no
// in-process simulation of a process image being replaced.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/testsock"
)

const (
	reexecHelperEnv   = "HV_TEST_REEXEC_DAEMON"
	reexecEndpointEnv = "HV_TEST_REEXEC_ENDPOINT"
	reexecLogEnv      = "HV_TEST_REEXEC_LOG"
)

// TestReexecDaemonHelper is not a test. It is the daemon the re-exec test
// drives, and it is also the image that the exec lands in.
func TestReexecDaemonHelper(t *testing.T) {
	if os.Getenv(reexecHelperEnv) == "" {
		t.Skip("helper process; driven by TestADaemonReexecsItselfWithoutRestartingItsAgents")
	}
	runReexecHelperDaemon()
}

// runReexecHelperDaemon is `hv daemon`, reduced to what the test needs and
// wired exactly as cmd/hv must wire it: an adopting Manager plus an Upgrader
// over it.
func runReexecHelperDaemon() {
	lf, err := os.OpenFile(os.Getenv(reexecLogEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper: open log:", err)
		os.Exit(70)
	}
	log := slog.New(slog.NewTextHandler(lf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mgr, report, adoptErr := session.NewDaemonManager()
	fmt.Fprintf(lf, "START pid=%d adopted=%v sessions=%d panes=%d dead=%d problems=%v err=%v\n",
		os.Getpid(), report.Adopted, report.Sessions, report.Panes, report.Dead, report.Problems, adoptErr)

	srv := NewServer(ServerOptions{
		Transport: DefaultTransport(),
		Endpoint:  Endpoint{Addr: os.Getenv(reexecEndpointEnv)},
		Logger:    log,
		Manager:   mgr,
		Upgrader:  NewUpgrader(UpgradeConfig{Source: mgr}),
		Version:   "reexec-test",
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := srv.Serve(ctx)
	fmt.Fprintf(lf, "STOP pid=%d err=%v\n", os.Getpid(), serveErr)
	// Not shutdownManager: this process is ending on purpose, and the panes are
	// the test's to clean up through the protocol.
	_ = lf.Close()
	os.Exit(0)
}

// procStartTime reads a pid's start time, which together with the pid uniquely
// identifies a process: a pid alone can be recycled, a (pid, starttime) pair
// cannot. Linux only; elsewhere the test falls back to the pid alone.
func procStartTime(pid int) (string, bool) {
	if runtime.GOOS != "linux" {
		return "", false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", false
	}
	// Field 22 is starttime, but field 2 (comm) may contain spaces, so parse
	// from the closing parenthesis.
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return "", false
	}
	fields := strings.Fields(string(b)[i+1:])
	// fields[0] is state, so starttime (field 22) is fields[19].
	if len(fields) < 20 {
		return "", false
	}
	return fields[19], true
}

func dialHelper(t *testing.T, ep Endpoint, budget time.Duration) *Client {
	t.Helper()
	deadline := time.Now().Add(budget)
	var last error
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		c, err := Dial(ctx, ClientOptions{Transport: DefaultTransport(), Endpoint: ep, Name: "reexec-test"})
		cancel()
		if err == nil {
			return c
		}
		last = err
		time.Sleep(time.Duration(10+attempt*10) * time.Millisecond)
	}
	t.Fatalf("no daemon answered on %s within %s: %v", ep, budget, last)
	return nil
}

func paneGridVia(t *testing.T, c *Client, sessionID, paneID string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := c.FetchSnapshot(ctx, SnapshotFetchRequest{SessionID: sessionID, PaneID: paneID})
	if err != nil {
		return ""
	}
	snap, err := pane.DecodeSnapshot(resp.Encoded)
	if err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	var b strings.Builder
	for _, row := range snap.Grid {
		for _, cell := range row.Cells(snap.Cols) {
			if cell.Content == "" {
				b.WriteByte(' ')
				continue
			}
			b.WriteString(cell.Content)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func waitForText(t *testing.T, what string, budget time.Duration, read func() string, want string) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if strings.Contains(read(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %q never appeared; last grid was:\n%s", what, want, read())
}

// TestADaemonReexecsItselfWithoutRestartingItsAgents is the lane's acceptance
// test. Read the file header for why it is shaped like this.
func TestADaemonReexecsItselfWithoutRestartingItsAgents(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes and execs them")
	}
	dir := testsock.Dir(t)
	ep := Endpoint{Addr: filepath.Join(dir, "d.sock")}
	logPath := filepath.Join(dir, "daemon.log")

	helper := exec.Command(os.Args[0], "-test.run=^TestReexecDaemonHelper$")
	helper.Env = append(os.Environ(),
		reexecHelperEnv+"=1",
		reexecEndpointEnv+"="+ep.Addr,
		reexecLogEnv+"="+logPath,
	)
	helper.Stdout, helper.Stderr = os.Stderr, os.Stderr
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper daemon: %v", err)
	}
	daemonPID := helper.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(daemonPID, syscall.SIGKILL)
		_, _ = helper.Process.Wait()
		if b, err := os.ReadFile(logPath); err == nil {
			t.Logf("helper daemon log:\n%s", b)
		}
	})

	c := dialHelper(t, ep, 30*time.Second)
	before := c.Hello()
	if before.PID != daemonPID {
		t.Fatalf("daemon reports pid %d, spawned %d", before.PID, daemonPID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	si, err := c.CreateSession(ctx, SessionCreateRequest{
		Name: "work", Cols: 80, Rows: 24,
		// A harmless long-running program that prints first: the print is what
		// the grid is checked for, the sleep is what has to survive.
		Command: []string{"/bin/sh", "-c", "printf 'SURVIVOR\\n'; sleep 300"},
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if len(si.Panes) != 1 {
		t.Fatalf("session has %d panes, want 1", len(si.Panes))
	}
	paneID := si.Panes[0].ID
	childPID := si.Panes[0].PID
	if childPID <= 0 {
		t.Fatalf("pane has no child pid: %+v", si.Panes[0])
	}
	childStart, haveStart := procStartTime(childPID)
	waitForText(t, "the agent's first output", 15*time.Second,
		func() string { return paneGridVia(t, c, si.ID, paneID) }, "SURVIVOR")

	// An attached client across the handoff must get a clean story, not a hang.
	att, err := c.Attach(ctx, AttachRequest{SessionID: si.ID, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if att.AttachID == "" {
		t.Fatal("attach returned no id")
	}

	resp, err := c.Upgrade(ctx, "re-exec acceptance test")
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if !resp.Accepted || resp.PID != daemonPID {
		t.Fatalf("upgrade response = %+v, want accepted from pid %d", resp, daemonPID)
	}

	// The attached client is dropped by the exec — every socket is
	// close-on-exec — and that is the documented contract: a client is cheap, a
	// pane is not. What must NOT happen is a client parked forever on a socket
	// whose peer is gone.
	select {
	case <-c.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("a client attached across the handoff hung instead of seeing its connection end")
	}
	if err := c.Err(); err == nil {
		t.Log("attached client ended with no error, which is a clean EOF")
	}
	_ = c.Close()

	// The new image.
	c2 := dialHelper(t, ep, 30*time.Second)
	t.Cleanup(func() { _ = c2.Close() })
	after := c2.Hello()
	if after.PID != before.PID {
		t.Fatalf("daemon pid changed %d -> %d: that is a restart, not an in-place upgrade, and the agents did not survive it",
			before.PID, after.PID)
	}
	if !after.StartedAt.After(before.StartedAt) {
		t.Fatalf("the daemon reports the same start time (%s); it did not re-exec", after.StartedAt)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	sessions, err := c2.ListSessions(ctx2)
	if err != nil {
		t.Fatalf("list sessions after the upgrade: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("%d session(s) survived the upgrade, want 1", len(sessions))
	}
	got := sessions[0]
	if got.ID != si.ID || got.Name != "work" {
		t.Fatalf("session came back as %+v, want id %s name work", got, si.ID)
	}
	if len(got.Panes) != 1 {
		t.Fatalf("%d pane(s) survived, want 1", len(got.Panes))
	}
	gp := got.Panes[0]
	if gp.Exited {
		t.Fatalf("the pane came back dead: %+v", gp)
	}
	// THE proof.
	if gp.PID != childPID {
		t.Fatalf("the agent's pid changed %d -> %d: it was restarted, which is the whole thing this mechanism exists to avoid",
			childPID, gp.PID)
	}
	if haveStart {
		nowStart, ok := procStartTime(childPID)
		if !ok {
			t.Fatalf("pid %d no longer exists, so the agent did not survive", childPID)
		}
		if nowStart != childStart {
			t.Fatalf("pid %d start time changed %s -> %s: same pid, different process", childPID, childStart, nowStart)
		}
	}
	if gp.ID != paneID {
		t.Fatalf("pane id changed %s -> %s; a client's bookmarks would all be stale", paneID, gp.ID)
	}

	// The grid survived.
	if grid := paneGridVia(t, c2, got.ID, gp.ID); !strings.Contains(grid, "SURVIVOR") {
		t.Fatalf("the pane's grid did not survive the handoff:\n%s", grid)
	}

	// And the terminal is LIVE in the new image, which a restored grid alone
	// would not prove: the line discipline echoes what is written, so this only
	// appears if the inherited master is being read by the new image's pump.
	if _, err := c2.WritePane(ctx2, got.ID, gp.ID, []byte("AFTERUPGRADE\r"), false); err != nil {
		t.Fatalf("write to the adopted pane: %v", err)
	}
	waitForText(t, "output from the adopted pane's terminal", 15*time.Second,
		func() string { return paneGridVia(t, c2, got.ID, gp.ID) }, "AFTERUPGRADE")

	// The new image must say, in its own log, that it adopted rather than
	// started clean. A daemon that quietly respawned would otherwise pass every
	// assertion above only by luck.
	assertHelperAdopted(t, logPath)

	// Tidy up: end the session through the protocol so the child is not
	// orphaned when the helper is killed.
	if err := c2.KillSession(ctx2, got.ID, true); err != nil {
		t.Errorf("kill session: %v", err)
	}
}

// assertHelperAdopted reads the helper's log and requires that the SECOND image
// reported an adoption with a live pane and no problems.
func assertHelperAdopted(t *testing.T, logPath string) {
	t.Helper()
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("open helper log: %v", err)
	}
	defer func() { _ = f.Close() }()
	var starts []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "START ") {
			starts = append(starts, sc.Text())
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read helper log: %v", err)
	}
	if len(starts) != 2 {
		t.Fatalf("helper logged %d starts, want 2 (the original image and the exec'd one): %v", len(starts), starts)
	}
	if strings.Contains(starts[0], "adopted=true") {
		t.Errorf("the FIRST image claimed to adopt a handoff: %s", starts[0])
	}
	second := starts[1]
	for _, want := range []string{"adopted=true", "sessions=1", "panes=1", "dead=0", "problems=[]", "err=<nil>"} {
		if !strings.Contains(second, want) {
			t.Errorf("the exec'd image's start line is missing %q: %s", want, second)
		}
	}
}

// TestUpgradeRefusesWhenItHasNothingToHandOver: a daemon with no Manager has no
// panes to carry, and an "upgrade" that is really just a restart must not be
// offered under that name.
func TestUpgradeRefusesWhenItHasNothingToHandOver(t *testing.T) {
	t.Parallel()
	up := NewUpgrader(UpgradeConfig{})
	ok, why := up.Supported()
	if ok {
		t.Fatal("an upgrader with no handoff source reported itself supported")
	}
	if !strings.Contains(why, "session manager") {
		t.Fatalf("reason = %q, want it to name the missing manager", why)
	}
	if err := up.Upgrade(context.Background()); !errors.Is(err, ErrUpgradeUnsupported) {
		t.Fatalf("Upgrade = %v, want ErrUpgradeUnsupported", err)
	}
}

// TestAFailedExecLeavesTheDaemonServing.
//
// PrepareHandoff quiesces every pane, so the window between it and the exec is
// the most dangerous moment in the daemon's life: a failure there, handled
// badly, leaves agents that are running but silent and PTY masters that the next
// agent would inherit. The contract is that Upgrade aborts before it reports,
// and this is what holds it to that.
func TestAFailedExecLeavesTheDaemonServing(t *testing.T) {
	t.Parallel()
	src := &countingSource{}
	up := NewUpgrader(UpgradeConfig{
		Source: src,
		Exec: func(string, []string, []string) error {
			return errors.New("exec refused by the test")
		},
	})
	err := up.Upgrade(context.Background())
	if err == nil {
		t.Fatal("Upgrade reported success although the exec failed")
	}
	if !strings.Contains(err.Error(), "exec refused by the test") {
		t.Fatalf("err = %v, want the exec's own failure named", err)
	}
	if src.prepared != 1 || src.aborted != 1 {
		t.Fatalf("prepared=%d aborted=%d, want 1 and 1: a quiesced Manager that is never aborted is a daemon full of silent agents",
			src.prepared, src.aborted)
	}
}

// TestAnExecThatReturnsSuccessIsTreatedAsFailure: a real execve either replaces
// the image or errors, so a nil return means the image was NOT replaced. Taking
// it as success would leave the Manager quiesced forever.
func TestAnExecThatReturnsSuccessIsTreatedAsFailure(t *testing.T) {
	t.Parallel()
	src := &countingSource{}
	up := NewUpgrader(UpgradeConfig{
		Source: src,
		Exec:   func(string, []string, []string) error { return nil },
	})
	if err := up.Upgrade(context.Background()); err == nil {
		t.Fatal("an exec that returned nil was treated as a successful upgrade")
	}
	if src.aborted != 1 {
		t.Fatalf("aborted=%d, want 1", src.aborted)
	}
}

// countingSource is a HandoffSource that hands over nothing and counts calls.
type countingSource struct {
	prepared int
	aborted  int
}

func (s *countingSource) PrepareHandoff() (*session.Handoff, []*os.File, error) {
	s.prepared++
	return &session.Handoff{Version: session.HandoffVersion, PID: os.Getpid()}, nil, nil
}

func (s *countingSource) AbortHandoff() error {
	s.aborted++
	return nil
}
