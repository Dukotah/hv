//go:build !windows && !darwin

package hook

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func procComm(pid int) (string, bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "comm"))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

func procStartTicks(pid int) (int64, bool) {
	_, ticks, ok := procStat(pid)
	return ticks, ok
}

// procStat reads ppid (field 4) and starttime (field 22) from /proc/<pid>/stat.
// The comm field is parenthesised and may itself contain spaces and brackets,
// so the parse starts after the LAST ')' — the same rule fleet/procfs.go uses.
func procStat(pid int) (ppid int, startTicks int64, ok bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return 0, 0, false
	}
	// Fields after comm: [0]=state, [1]=ppid, ... [19]=starttime.
	f := strings.Fields(s[i+2:])
	if len(f) < 20 {
		return 0, 0, false
	}
	ppid, err = strconv.Atoi(f[1])
	if err != nil {
		return 0, 0, false
	}
	startTicks, err = strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return ppid, startTicks, true
}
