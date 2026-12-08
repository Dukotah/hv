//go:build !windows

package platform

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

// processAlive: signal 0 reaches the process, and on Linux it is not a zombie
// waiting for an adoptive parent to reap it (a zombie runs nothing).
func processAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true // no procfs (macOS): signal 0 is the best answer there is
	}
	// The state follows the parenthesised command name: "pid (comm) S ...".
	s := string(b)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] != 'Z'
	}
	return true
}
