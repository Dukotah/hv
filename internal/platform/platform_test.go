package platform

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// treeRoleEnv makes the test binary play one node of a process tree instead
// of running tests: "parent" starts a "child" and prints its pid, and both
// then sleep until killed. The test binary rather than sleep/ping, so the tree
// is the same shape on every OS.
const treeRoleEnv = "HV_PLATFORM_TEST_TREE_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(treeRoleEnv) {
	case "parent":
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), treeRoleEnv+"=child")
		if err := child.Start(); err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		fmt.Println(child.Process.Pid)
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	case "child":
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestKillProcessTreeLeavesNoChildRunning starts parent -> child with
// DetachedSysProcAttr, kills the parent's tree, and requires both gone: the
// whole reason the package exists is that killing only the direct child
// leaves the agent's subprocesses running.
func TestKillProcessTreeLeavesNoChildRunning(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real processes")
	}
	parent := exec.Command(os.Args[0])
	parent.Env = append(os.Environ(), treeRoleEnv+"=parent")
	parent.SysProcAttr = DetachedSysProcAttr()
	out, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = parent.Wait(); close(exited) }()

	line, err := bufio.NewReader(out).ReadString('\n')
	childPID, convErr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || convErr != nil {
		_ = parent.Process.Kill()
		t.Fatalf("parent did not report its child: %q, %v", line, err)
	}
	t.Cleanup(func() {
		// Never leave a stray process on a failed run.
		if p, err := os.FindProcess(childPID); err == nil {
			_ = p.Kill()
		}
	})
	if !processAlive(childPID) {
		t.Fatalf("child %d is not running before the kill", childPID)
	}

	if err := KillProcessTree(parent.Process.Pid); err != nil {
		t.Fatalf("KillProcessTree: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		_ = parent.Process.Kill()
		t.Fatal("the parent survived KillProcessTree")
	}
	deadline := time.Now().Add(10 * time.Second)
	for processAlive(childPID) {
		if time.Now().After(deadline) {
			t.Fatalf("child %d is still running after its tree was killed", childPID)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestKillProcessTreeOfAnExitedProcessIsNotAnError: the documented contract a
// teardown relies on, since an agent that already exited is the common case.
func TestKillProcessTreeOfAnExitedProcessIsNotAnError(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a real process")
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), treeRoleEnv+"=none")
	cmd.Args = append(cmd.Args, "-test.run=^$")
	cmd.SysProcAttr = DetachedSysProcAttr()
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := KillProcessTree(cmd.Process.Pid); err != nil {
		t.Errorf("KillProcessTree of an exited, reaped process = %v, want nil", err)
	}
}

func TestKillProcessTreeNoopOnInvalidPID(t *testing.T) {
	if err := KillProcessTree(0); err != nil {
		t.Errorf("KillProcessTree(0) = %v, want nil", err)
	}
	if err := KillProcessTree(-5); err != nil {
		t.Errorf("KillProcessTree(-5) = %v, want nil", err)
	}
}

func TestTranslatePathPassthrough(t *testing.T) {
	// Non-Windows-drive paths are returned unchanged regardless of OS.
	for _, p := range []string{"", "/home/user/repo", "relative/path"} {
		if got := TranslatePath(p); got != p {
			t.Errorf("TranslatePath(%q) = %q, want unchanged", p, got)
		}
	}
}

// TestWSLPathRewrite tests the rewrite on every OS; TranslatePath applies it
// only under WSL.
func TestWSLPathRewrite(t *testing.T) {
	cases := map[string]string{
		`C:\Users\me\webapp`: "/mnt/c/Users/me/webapp",
		"D:/data":            "/mnt/d/data",
		"e:":                 "/mnt/e/",
		`z:rel\dir`:          "/mnt/z/rel/dir",
		"":                   "",
		"/home/me":           "/home/me",
		`\\server\share`:     `\\server\share`,
		"1:/x":               "1:/x",
		"C":                  "C",
	}
	for in, want := range cases {
		if got := wslPath(in); got != want {
			t.Errorf("wslPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTranslatePathWSL(t *testing.T) {
	if !IsWSL() {
		t.Skip("translation only applies under WSL")
	}
	if got := TranslatePath(`C:\Users\me\webapp`); got != "/mnt/c/Users/me/webapp" {
		t.Errorf("TranslatePath = %q", got)
	}
}
