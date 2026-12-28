package hook

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinHookRecordsAgentAncestor(t *testing.T) {
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })

	// Treat this test binary as the agent and its child as the intermediate
	// shell. The walk must cross a real parent boundary without needing a
	// particular coding agent installed or touching an existing session.
	name := filepath.Base(os.Args[0])
	if len(name) > 16 {
		name = name[:16] // Darwin's p_comm is limited to 16 bytes.
	}
	oldNames, oldParent := agentAncestorNames, hookParentPID
	agentAncestorNames = []string{strings.ToLower(name)}
	hookParentPID = func() int { return child.Process.Pid }
	t.Cleanup(func() { agentAncestorNames, hookParentPID = oldNames, oldParent })

	dir := t.TempDir()
	if err := Handle(HarnessClaudeCode, EventStop, payloadJSON(t, EventStop, nil), dir); err != nil {
		t.Fatal(err)
	}
	entries, err := (&Store{Dir: dir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d hook entries, want 1", len(entries))
	}
	e := entries[0]
	if e.PID != os.Getpid() || e.StartTicks <= 0 {
		t.Fatalf("hook reported pid %d and start %d, want ancestor %d and a positive start", e.PID, e.StartTicks, os.Getpid())
	}
	if ticks, ok := ProcessStart(e.PID); !ok || ticks != e.StartTicks {
		t.Fatalf("start = %d, %v; want %d, true", ticks, ok, e.StartTicks)
	}
	if parent, ok := ParentPID(child.Process.Pid); !ok || parent != os.Getpid() {
		t.Fatalf("parent = %d, %v; want %d, true", parent, ok, os.Getpid())
	}
	if !e.ProcessLive() {
		t.Fatal("hook entry must identify the live test ancestor")
	}
	e.StartTicks++
	if e.ProcessLive() {
		t.Fatal("a different start identity must not match the same pid")
	}
}

func TestDarwinProcessIdentityDisappearsAfterExit(t *testing.T) {
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	pid := child.Process.Pid
	ticks, ok := ProcessStart(pid)
	if !ok || ticks <= 0 {
		t.Fatalf("live child process start = %d, %v", ticks, ok)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if (Entry{PID: pid, StartTicks: ticks}).ProcessLive() {
		t.Fatal("exited child must no longer match its original process identity")
	}
}
