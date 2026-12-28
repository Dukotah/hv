package hook

import "golang.org/x/sys/unix"

// macOS has no /proc filesystem. Like fleet's macOS process reader, use the
// kernel's kinfo_proc records; a hook only needs one ancestor at a time, so
// query by pid rather than reading every process or its arguments.
func darwinProc(pid int) (*unix.KinfoProc, bool) {
	if pid <= 0 {
		return nil, false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return nil, false
	}
	return kp, true
}

func procComm(pid int) (string, bool) {
	kp, ok := darwinProc(pid)
	if !ok {
		return "", false
	}
	return unix.ByteSliceToString(kp.Proc.P_comm[:]), true
}

func procStat(pid int) (ppid int, startTicks int64, ok bool) {
	kp, ok := darwinProc(pid)
	if !ok {
		return 0, 0, false
	}
	// StartTicks is compared for equality, never across operating systems.
	// Keep the full microsecond precision of Darwin's process start timeval.
	if sec, nsec := kp.Proc.P_starttime.Unix(); sec > 0 {
		startTicks = sec*1_000_000 + nsec/1_000
	}
	return int(kp.Eproc.Ppid), startTicks, true
}

func procStartTicks(pid int) (int64, bool) {
	_, ticks, ok := procStat(pid)
	return ticks, ok && ticks > 0
}
