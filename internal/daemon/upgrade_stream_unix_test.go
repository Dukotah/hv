//go:build !windows

package daemon

// This file holds the other half of the lane's claim. The acceptance test in
// upgrade_reexec_unix_test.go proves the AGENT survived; this one proves its
// OUTPUT did, which is a separate property and the one most easily got wrong.
//
// Terminal bytes are not idempotent. A grid is built by applying a byte stream
// in order, so a chunk that goes missing leaves the rest of the screen written
// to the wrong place, and a chunk applied twice does the same damage in the
// other direction. "The pane came back" is therefore not enough: a pane that
// was printing throughout the upgrade must end up with a grid that reads as if
// nothing happened.
//
// The oracle is a program that numbers its own output. Any loss shows up as a
// gap in the numbers and any duplication as a repeat, both of which an
// assertion can state exactly — unlike "the grid looks right", which is what a
// test of a mid-stream handoff degenerates into if the program under it prints
// anything less structured.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/testsock"
)

var streamLine = regexp.MustCompile(`L(\d+)`)

// gridSequence pulls the numbered lines out of a grid, in the order they appear
// on screen.
func gridSequence(grid string) []int {
	var out []int
	for _, m := range streamLine.FindAllStringSubmatch(grid, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	return out
}

// TestAPanePrintingThroughoutAnUpgradeKeepsEveryLineExactlyOnce.
//
// The fence that makes this true is in session.PrepareHandoff: the output pump
// is STOPPED before the snapshot is taken, so everything already read is in the
// snapshot and everything written since is still in the kernel's PTY buffer,
// which the exec does not disturb. Either half missing would show here — a
// snapshot taken while the pump still ran would lose the lines read between the
// two, and a new image that replayed rather than continued would repeat them.
func TestAPanePrintingThroughoutAnUpgradeKeepsEveryLineExactlyOnce(t *testing.T) {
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
	})

	c := dialHelper(t, ep, 30*time.Second)
	before := c.Hello()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// A tall pane and a slow cadence on purpose: the whole point is for the
	// final grid to still hold lines from BOTH sides of the upgrade, so that
	// the boundary itself is what the assertion covers. A fast printer in a
	// short pane would scroll the boundary away and leave the test proving
	// only that the pane still prints.
	si, err := c.CreateSession(ctx, SessionCreateRequest{
		Name: "stream", Cols: 80, Rows: 40,
		Command: []string{"/bin/sh", "-c", `i=0; while :; do i=$((i+1)); printf 'L%d\n' "$i"; sleep 0.05; done`},
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	paneID := si.Panes[0].ID
	childPID := si.Panes[0].PID

	// Let it get going, so there is a real stream to interrupt.
	waitForText(t, "the stream to start", 15*time.Second,
		func() string { return paneGridVia(t, c, si.ID, paneID) }, "L10")
	seqBefore := gridSequence(paneGridVia(t, c, si.ID, paneID))
	if len(seqBefore) == 0 {
		t.Fatal("no numbered lines on the grid before the upgrade")
	}
	lastBefore := seqBefore[len(seqBefore)-1]

	if _, err := c.Upgrade(ctx, "mid-stream exactness test"); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	select {
	case <-c.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("the control connection never ended, so the daemon never exec'd")
	}
	_ = c.Close()

	c2 := dialHelper(t, ep, 30*time.Second)
	t.Cleanup(func() { _ = c2.Close() })
	after := c2.Hello()
	if after.PID != before.PID || !after.StartedAt.After(before.StartedAt) {
		t.Fatalf("this is not the exec'd image (pid %d->%d, started %s->%s)",
			before.PID, after.PID, before.StartedAt, after.StartedAt)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel2()
	sessions, err := c2.ListSessions(ctx2)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	if len(sessions) != 1 || len(sessions[0].Panes) != 1 {
		t.Fatalf("the pane did not survive the upgrade: %+v", sessions)
	}
	got := sessions[0]
	if got.Panes[0].PID != childPID {
		t.Fatalf("the printer was restarted (%d -> %d), so this test could not tell loss from a fresh start",
			childPID, got.Panes[0].PID)
	}

	// Wait until the stream has visibly continued past the upgrade, so the grid
	// covers the boundary from both sides.
	waitForText(t, "the stream to continue in the new image", 20*time.Second,
		func() string { return paneGridVia(t, c2, got.ID, got.Panes[0].ID) },
		"L"+strconv.Itoa(lastBefore+8))

	grid := paneGridVia(t, c2, got.ID, got.Panes[0].ID)
	seq := gridSequence(grid)
	if len(seq) < 3 {
		t.Fatalf("only %d numbered lines on the final grid, too few to judge:\n%s", len(seq), grid)
	}
	// The boundary must be inside the window about to be checked, or the
	// exactness assertions below would pass on one side of the upgrade alone.
	// It is checked FIRST because the commonest way to break this is for the
	// handoff to carry no grid at all, and "the lines from before the upgrade
	// are not here" is the accurate account of that rather than a consequence
	// of it.
	if seq[0] > lastBefore {
		t.Fatalf("the grid starts at L%d, after the upgrade at L%d: the output from before the handoff was not carried across it\n%s",
			seq[0], lastBefore, grid)
	}
	if seq[len(seq)-1] <= lastBefore {
		t.Fatalf("the grid ends at L%d, at or before the upgrade at L%d: the pane stopped printing into it\n%s",
			seq[len(seq)-1], lastBefore, grid)
	}
	for i := 1; i < len(seq); i++ {
		switch {
		case seq[i] == seq[i-1]:
			t.Fatalf("line L%d appears twice in a row: output was replayed across the handoff, which corrupts a terminal exactly as badly as losing it\n%s",
				seq[i], grid)
		case seq[i] != seq[i-1]+1:
			t.Fatalf("the sequence jumps L%d -> L%d: %d line(s) of the agent's output vanished across the handoff\n%s",
				seq[i-1], seq[i], seq[i]-seq[i-1]-1, grid)
		}
	}
	if err := c2.KillSession(ctx2, got.ID, true); err != nil {
		t.Errorf("kill session: %v", err)
	}
}
