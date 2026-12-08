package fleet

import (
	"context"
	"fmt"
	"os"
	"sort"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// platformProcs is the macOS process table, shaped like the /proc one.
//
// macOS has no procfs. The table comes from sysctl kern.proc.all (one call,
// every process: pid, ppid, the 16-byte p_comm, start time and owner), and
// each process's command line and executable path from kern.procargs2. Both
// are plain sysctls through golang.org/x/sys/unix, so this needs no cgo and
// release builds stay CGO_ENABLED=0. The working directory is the one thing
// sysctl does not expose; it comes from proc_pidinfo (procCWD below).
//
// The kernel lets an unprivileged user read the arguments and working
// directory of their OWN processes only, so for anyone else's (root's daemons
// are half the table on a Mac) those calls are not made: they would fail, and
// an agent the user can talk to runs as the user. Such a process still appears,
// identified by its p_comm alone, which is what /proc gives for a process whose
// cmdline is unreadable.
func platformProcs(ctx context.Context) ([]Proc, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("fleet: sysctl kern.proc.all: %w", err)
	}
	uid := uint32(os.Getuid())
	var cwdBuf procVnodePathInfo
	out := make([]Proc, 0, len(kps))
	for i := range kps {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		kp := &kps[i]
		pid := int(kp.Proc.P_pid)
		if pid <= 0 {
			continue // kernel_task
		}
		p := Proc{
			PID:  pid,
			PPID: int(kp.Eproc.Ppid),
			Comm: cString(kp.Proc.P_comm[:]),
		}
		if sec, nsec := kp.Proc.P_starttime.Unix(); sec > 0 {
			p.Started = time.Unix(sec, nsec)
		}
		if uid == 0 || kp.Eproc.Ucred.Uid == uid {
			if b, err := unix.SysctlRaw("kern.procargs2", pid); err == nil {
				if exe, argv, ok := parseProcArgs2(b); ok {
					p.Exe, p.Argv = exe, argv
				}
			}
			p.CWD = procCWD(pid, &cwdBuf)
		}
		if p.Comm == "" && len(p.Argv) == 0 {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

// platformChildMap is the parent→children map for the whole machine, from the
// same single sysctl: no per-process call at all.
func platformChildMap(ctx context.Context) (map[int][]int, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("fleet: sysctl kern.proc.all: %w", err)
	}
	kids := make(map[int][]int, len(kps))
	for i := range kps {
		pid, ppid := int(kps[i].Proc.P_pid), int(kps[i].Eproc.Ppid)
		if pid > 0 && ppid > 0 && pid != ppid {
			kids[ppid] = append(kids[ppid], pid)
		}
	}
	return kids, ctx.Err()
}

// proc_pidinfo(PROC_PIDVNODEPATHINFO) from <sys/proc_info.h>. libproc's
// proc_pidinfo is a thin wrapper over the proc_info syscall, which is called
// directly here because the wrapper is only reachable through cgo (or a
// hand-written libSystem trampoline, which is more code to get wrong than the
// one call it replaces). x/sys marks the direct route deprecated because
// Apple does not promise syscall numbers; proc_info has been 336 since 10.5,
// it goes through libSystem's syscall() either way, and the darwin test
// checks the answer against os.Getwd on every CI run. If it ever stops
// working the cost is an empty CWD, never a wrong one: the size check below
// rejects any reply that is not exactly the struct asked for.
const (
	procInfoCallPIDInfo     = 2 // PROC_INFO_CALL_PIDINFO
	procPIDVnodePathInfo    = 9 // PROC_PIDVNODEPATHINFO
	vnodeInfoSize           = 152
	maxPathLen              = 1024 // MAXPATHLEN
	vnodeInfoPathSize       = vnodeInfoSize + maxPathLen
	procVnodePathInfoLength = 2 * vnodeInfoPathSize
)

// procVnodePathInfo is struct proc_vnodepathinfo: the current directory's
// vnode_info_path, then the root directory's. Each is a 152-byte struct
// vnode_info (stat-like fields hv does not need) followed by the path.
type procVnodePathInfo [procVnodePathInfoLength]byte

// procCWD is a process's working directory, or "" when the kernel will not
// say. The buffer is the caller's so one scan reuses one 2 KiB array instead
// of allocating per process.
func procCWD(pid int, buf *procVnodePathInfo) string {
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, //nolint:staticcheck // see the comment on the constants above
		procInfoCallPIDInfo, uintptr(pid), procPIDVnodePathInfo, 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if errno != 0 || int(n) != len(buf) {
		return ""
	}
	return cString(buf[vnodeInfoSize:vnodeInfoPathSize])
}
