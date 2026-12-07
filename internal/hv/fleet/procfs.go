package fleet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// This file enumerates the process table with the standard library, by reading
// /proc.
//
// The contract asked for gopsutil/v4, and gopsutil/v4 is listed in go.mod — but
// as an unresolvable indirect: its transitive dependency
// github.com/tklauser/go-sysconf has no go.sum entry and is not in the module
// cache, so importing gopsutil/v4/process fails the build and adding the entry
// is out of this workstream's scope. Everything needed here (comm, argv, exe,
// cwd, ppid, start time) is three files under /proc/<pid>, so the fallback costs
// nothing but portability, and it is cheaper than gopsutil besides: no cgo, no
// per-process allocation of a Process struct.
//
// The seam is HarnessSource.Procs and Tmux.Descendants. Swapping gopsutil back
// in means writing one function with the same signature; nothing else changes.

// procRoot is the procfs mount, overridable in tests.
var procRoot = "/proc"

// clockTicks is the kernel's USER_HZ. Reading it properly is what go-sysconf is
// for; it is 100 on every Linux port Go supports, and a wrong value here only
// skews StartedAt, never identity or state.
const clockTicks = 100

// listProcs enumerates every readable process. Per-process failures are
// expected — a process exits mid-scan, another user owns it — and cost only
// that process's detail. A process whose name and argv are both unreadable is
// dropped, because identification would have nothing to match on.
func listProcs(ctx context.Context) ([]Proc, error) {
	if runtime.GOOS != "linux" {
		return platformProcs(ctx)
	}
	pids, err := readPIDs()
	if err != nil {
		return nil, err
	}
	boot, bootErr := bootTime()

	out := make([]Proc, 0, len(pids))
	for _, pid := range pids {
		if ctx.Err() != nil {
			return out, errors.Join(ctx.Err(), bootErr)
		}
		p, ok := readProc(pid, boot)
		if !ok {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, bootErr
}

func readPIDs() ([]int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("fleet: read %s: %w", procRoot, err)
	}
	pids := make([]int, 0, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func readProc(pid int, boot time.Time) (Proc, bool) {
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	argv := readArgv(filepath.Join(dir, "cmdline"))
	comm := readComm(filepath.Join(dir, "comm"))
	if comm == "" && len(argv) == 0 {
		return Proc{}, false
	}
	p := Proc{PID: pid, Comm: comm, Argv: argv}
	if exe, err := os.Readlink(filepath.Join(dir, "exe")); err == nil {
		p.Exe = exe
	}
	if cwd, err := os.Readlink(filepath.Join(dir, "cwd")); err == nil {
		p.CWD = cwd
	}
	if ppid, ticks, ok := readStat(filepath.Join(dir, "stat")); ok {
		p.PPID = ppid
		if !boot.IsZero() && ticks > 0 {
			p.Started = boot.Add(time.Duration(ticks) * time.Second / clockTicks)
		}
	}
	return p, true
}

func readArgv(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	parts := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func readComm(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// readStat pulls ppid and starttime out of /proc/<pid>/stat. The comm field is
// in parentheses and may itself contain spaces and parentheses, so the fields
// are counted from the LAST ')' — splitting the whole line on spaces is the
// classic bug here.
func readStat(path string) (ppid int, startTicks int64, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	line := string(b)
	close := strings.LastIndexByte(line, ')')
	if close < 0 || close+2 >= len(line) {
		return 0, 0, false
	}
	// Fields after comm, 1-indexed from state: 1=state, 2=ppid, ... 20=starttime.
	fields := strings.Fields(line[close+1:])
	if len(fields) < 20 {
		return 0, 0, false
	}
	ppid, err = strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, false
	}
	startTicks, err = strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return ppid, 0, true
	}
	return ppid, startTicks, true
}

var (
	bootMu sync.Mutex
	bootAt time.Time
)

// bootTime reads btime from /proc/stat. The answer does not change while we
// run, so a success is cached forever; a FAILURE is not. Caching the failure
// would mean one unreadable read — a momentary EMFILE, a sandbox that masks
// /proc/stat for a moment — costs every StartedAt for the rest of the process
// lifetime and puts a permanent error in front of the user. Retrying costs one
// small file read per scan on a machine where it is broken anyway.
func bootTime() (time.Time, error) {
	bootMu.Lock()
	defer bootMu.Unlock()
	if !bootAt.IsZero() {
		return bootAt, nil
	}
	at, err := readBootTime()
	if err != nil {
		return time.Time{}, err
	}
	bootAt = at
	return bootAt, nil
}

func readBootTime() (time.Time, error) {
	f, err := os.Open(filepath.Join(procRoot, "stat"))
	if err != nil {
		return time.Time{}, fmt.Errorf("fleet: read %s/stat: %w", procRoot, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "btime ")
		if !ok {
			continue
		}
		secs, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("fleet: parse btime: %w", err)
		}
		if secs <= 0 {
			return time.Time{}, fmt.Errorf("fleet: implausible btime %d in %s/stat", secs, procRoot)
		}
		return time.Unix(secs, 0), nil
	}
	if err := sc.Err(); err != nil {
		return time.Time{}, fmt.Errorf("fleet: scan %s/stat: %w", procRoot, err)
	}
	return time.Time{}, errors.New("fleet: no btime line in /proc/stat")
}

// childMap is ppid -> pids, from one pass over /proc. It is built once per
// scan and walked per pane (walkTree), because the map is the same for every
// pane and re-reading the process table per pane is what turns a fleet refresh
// into a stall. Tmux.Targets is the only caller and holds it for exactly one
// call, so a process that exits mid-scan costs one stale entry, not a leak.
// childMapFn is the indirection Tmux.Targets calls, so a test can prove the
// process table is read once per scan rather than once per pane. The guarantee
// is a performance contract, and a performance contract nobody asserts is a
// comment.
var childMapFn = childMap

func childMap(ctx context.Context) (map[int][]int, error) {
	if runtime.GOOS != "linux" {
		return platformChildMap(ctx)
	}
	pids, err := readPIDs()
	if err != nil {
		return nil, err
	}
	kids := make(map[int][]int, len(pids))
	for _, pid := range pids {
		if ctx.Err() != nil {
			return kids, ctx.Err()
		}
		if ppid, _, ok := readStat(filepath.Join(procRoot, strconv.Itoa(pid), "stat")); ok && ppid > 0 {
			kids[ppid] = append(kids[ppid], pid)
		}
	}
	return kids, nil
}

// walkTree is breadth-first and depth-bounded. A pane holds a shell, maybe a
// wrapper, then the agent and its children; deeper than that is a build tree we
// do not need and must not spend a UI frame on.
func walkTree(kids map[int][]int, root int) []int {
	var out []int
	seen := map[int]bool{root: true}
	frontier := []int{root}
	for depth := 0; depth < maxTreeDepth && len(frontier) > 0; depth++ {
		var next []int
		for _, cur := range frontier {
			for _, kid := range kids[cur] {
				if kid <= 0 || seen[kid] {
					continue
				}
				seen[kid] = true
				out = append(out, kid)
				next = append(next, kid)
			}
		}
		frontier = next
	}
	sort.Ints(out)
	return out
}
