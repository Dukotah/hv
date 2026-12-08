package fleet

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestDarwinProcsFindThisTestProcess is the proof that the sysctl reader is
// right on a real Mac, field by field, against values the test can know
// independently: its own pid, parent, argv, binary and working directory. Each
// of those comes from a different part of procs_darwin.go (kinfo_proc,
// kern.procargs2, proc_pidinfo), so a wrong struct offset or a misread buffer
// fails here rather than as an agent that silently never appears.
func TestDarwinProcsFindThisTestProcess(t *testing.T) {
	procs, err := listProcs(context.Background())
	if err != nil {
		t.Fatalf("listProcs: %v", err)
	}
	if len(procs) < 2 {
		t.Fatalf("listProcs found %d processes", len(procs))
	}
	if !slices.IsSortedFunc(procs, func(a, b Proc) int { return a.PID - b.PID }) {
		t.Error("procs must be pid-ordered, as on Linux")
	}
	i := slices.IndexFunc(procs, func(p Proc) bool { return p.PID == os.Getpid() })
	if i < 0 {
		t.Fatalf("this process (pid %d) is not in the table", os.Getpid())
	}
	self := procs[i]
	t.Logf("self: %+v", self)

	if self.PPID != os.Getppid() {
		t.Errorf("PPID = %d, want %d", self.PPID, os.Getppid())
	}
	want := filepath.Base(os.Args[0])
	if len(want) > 16 {
		want = want[:16]
	}
	if self.Comm != want {
		t.Errorf("Comm = %q, want %q (p_comm is the image name, cut at 16 bytes)", self.Comm, want)
	}
	if !slices.Equal(self.Argv, os.Args) {
		t.Errorf("Argv = %q, want %q", self.Argv, os.Args)
	}
	exe, _ := os.Executable()
	if !sameFile(self.Exe, exe) {
		t.Errorf("Exe = %q, want the test binary %q", self.Exe, exe)
	}
	wd, _ := os.Getwd()
	if !sameFile(self.CWD, wd) {
		t.Errorf("CWD = %q, want %q", self.CWD, wd)
	}
	if self.Started.IsZero() || self.Started.After(time.Now()) || time.Since(self.Started) > time.Hour {
		t.Errorf("Started = %v, want a moment ago", self.Started)
	}
}

// TestDarwinChildMapSeesAChildItStarted: the tree hv walks from a pane's shell
// to the agent under it.
func TestDarwinChildMapSeesAChildItStarted(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	kids, err := childMap(context.Background())
	if err != nil {
		t.Fatalf("childMap: %v", err)
	}
	if !slices.Contains(walkTree(kids, os.Getpid()), cmd.Process.Pid) {
		t.Fatalf("child %d not under pid %d: %v", cmd.Process.Pid, os.Getpid(), kids[os.Getpid()])
	}

	procs, err := listProcs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(procs, func(p Proc) bool { return p.PID == cmd.Process.Pid })
	if i < 0 {
		t.Fatal("the child is not in the process list")
	}
	if c := procs[i]; c.Comm != "sleep" || !slices.Equal(c.Argv, []string{"sleep", "30"}) || c.PPID != os.Getpid() {
		t.Errorf("child = %+v, want comm sleep, argv [sleep 30], ppid %d", c, os.Getpid())
	}
}

// sameFile compares paths the way macOS hands them out: /var is a symlink to
// /private/var, and the kernel reports the resolved form.
func sameFile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return ra == rb
}
