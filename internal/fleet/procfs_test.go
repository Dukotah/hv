package fleet

import (
	"context"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeProcRoot points procRoot at a temp dir and clears the cached boot time,
// so one test's fake clock cannot leak into another's.
func fakeProcRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldRoot := procRoot
	procMu := func() {
		bootMu.Lock()
		defer bootMu.Unlock()
		bootAt = time.Time{}
	}
	procRoot = dir
	procMu()
	t.Cleanup(func() {
		procRoot = oldRoot
		procMu()
	})
	return dir
}

// TestBootTimeDoesNotCacheAFailure is the bug this replaced: the answer was
// memoised with sync.Once, so ONE unreadable /proc/stat — a momentary EMFILE,
// a sandbox that masks it for an instant — poisoned every StartedAt and every
// scan's error for the rest of the process's life.
func TestBootTimeDoesNotCacheAFailure(t *testing.T) {
	dir := fakeProcRoot(t)

	if _, err := bootTime(); err == nil {
		t.Fatal("a missing /proc/stat must be an error")
	}

	writeProcFile(t, dir, "stat", "cpu  1 2 3\nbtime 1700000000\nprocesses 42\n")

	got, err := bootTime()
	if err != nil {
		t.Fatalf("bootTime must retry after a failure, got %v", err)
	}
	if want := time.Unix(1700000000, 0); !got.Equal(want) {
		t.Errorf("bootTime = %v, want %v", got, want)
	}
}

func TestReadBootTime(t *testing.T) {
	tests := []struct {
		name    string
		stat    string
		want    int64
		wantErr string
	}{
		{name: "btime among other lines", stat: "cpu 1\nbtime 1700000000\nprocs 2\n", want: 1700000000},
		{name: "no btime line", stat: "cpu 1\nprocs 2\n", wantErr: "no btime"},
		{name: "unparsable btime", stat: "btime later\n", wantErr: "parse btime"},
		{name: "implausible btime", stat: "btime 0\n", wantErr: "implausible"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fakeProcRoot(t)
			writeProcFile(t, dir, "stat", tt.stat)
			got, err := readBootTime()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Unix() != tt.want {
				t.Errorf("got %v, want unix %d", got, tt.want)
			}
		})
	}
}

// TestListProcsFromFakeProcfs runs the whole enumeration over a /proc we wrote,
// which is the only way to assert the pieces compose: pid discovery, the three
// per-process files, the boot-relative start time and the pid ordering.
func TestListProcsFromFakeProcfs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the /proc reader runs only on Linux; elsewhere listProcs and childMap read the platform table")
	}
	dir := fakeProcRoot(t)
	writeProcFile(t, dir, "stat", "btime 1700000000\n")

	write := func(pid int, comm, argv string, ppid int, startTicks string) {
		writeProcFile(t, dir, filepath.Join(strconv.Itoa(pid), "comm"), comm+"\n")
		if argv != "" {
			writeProcFile(t, dir, filepath.Join(strconv.Itoa(pid), "cmdline"), argv)
		}
		fields := []string{strconv.Itoa(pid), "(" + comm + ")", "S", strconv.Itoa(ppid)}
		for i := 4; i < 22; i++ {
			fields = append(fields, "0")
		}
		fields[21] = startTicks
		writeProcFile(t, dir, filepath.Join(strconv.Itoa(pid), "stat"), strings.Join(fields, " ")+"\n")
	}

	write(922, "claude", "claude\x00--model\x00opus\x00", 904, "500")
	write(904, "bash", "bash\x00", 1, "400")
	// A non-numeric entry and a pid with nothing readable must both be skipped.
	writeProcFile(t, dir, "self/comm", "ignored\n")

	procs, err := listProcs(context.Background())
	if err != nil {
		t.Fatalf("listProcs: %v", err)
	}
	if len(procs) != 2 {
		t.Fatalf("got %d procs, want 2: %+v", len(procs), procs)
	}
	if procs[0].PID != 904 || procs[1].PID != 922 {
		t.Errorf("procs must be pid-ordered, got %d then %d", procs[0].PID, procs[1].PID)
	}
	claude := procs[1]
	if claude.Comm != "claude" || len(claude.Argv) != 3 || claude.PPID != 904 {
		t.Fatalf("claude proc mapped wrong: %+v", claude)
	}
	if want := time.Unix(1700000000, 0).Add(5 * time.Second); !claude.Started.Equal(want) {
		t.Errorf("Started = %v, want %v (500 ticks at %d Hz after boot)", claude.Started, want, clockTicks)
	}
}

// TestListProcsHonoursContext: a cancelled scan returns what it had, not a
// full walk of every process on the machine.
func TestListProcsHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := listProcs(ctx); err == nil {
		t.Fatal("a cancelled listProcs must report the cancellation")
	}
}

func TestChildMapFromFakeProcfs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the /proc reader runs only on Linux; elsewhere listProcs and childMap read the platform table")
	}
	dir := fakeProcRoot(t)
	for pid, ppid := range map[int]int{904: 1, 922: 904, 1000: 922, 1001: 922} {
		fields := []string{strconv.Itoa(pid), "(p)", "S", strconv.Itoa(ppid)}
		for i := 4; i < 22; i++ {
			fields = append(fields, "0")
		}
		writeProcFile(t, dir, filepath.Join(strconv.Itoa(pid), "stat"), strings.Join(fields, " ")+"\n")
	}
	kids, err := childMap(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := walkTree(kids, 904)
	want := []int{922, 1000, 1001}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
