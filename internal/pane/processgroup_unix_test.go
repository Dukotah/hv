//go:build !windows

package pane

import (
	"os"
	"syscall"
	"testing"
)

// TestPaneChildGetsItsOwnProcessGroup is the safety assertion behind
// killPaneTree: the pane's teardown signals a process GROUP, so the child must
// be the leader of its own.
//
// If it is not, that group is hv's own, and Close() would signal hv, its parent
// shell and — under `go test` — whatever session the developer is sitting in.
// killPaneTree guards against that at teardown time; this test checks the thing
// the guard exists for is actually true, so the guard never has to fire.
func TestPaneChildGetsItsOwnProcessGroup(t *testing.T) {
	sh := shellOr(t, "sh")
	p, err := Start(Config{Cols: 30, Rows: 8, Command: sh, Args: []string{"-c", "while true; do sleep 1; done"}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	pid := p.Pid()
	if pid <= 0 {
		t.Fatal("the pane has no pid")
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatal(err)
	}
	if pgid != pid {
		t.Fatalf("the pane's child (pid %d) is in process group %d, not its own: "+
			"a group kill at teardown would signal hv's own group", pid, pgid)
	}
	if own, err := syscall.Getpgid(os.Getpid()); err == nil && own == pgid {
		t.Fatalf("the pane's child shares hv's process group (%d)", own)
	}
}
