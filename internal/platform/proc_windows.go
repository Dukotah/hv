//go:build windows

package platform

import (
	"fmt"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

func detachedSysProcAttr() *syscall.SysProcAttr {
	// A new process group also keeps a Ctrl+C or console close aimed at hv
	// from reaching the child.
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

func killProcessTree(pid int) error {
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	// No console window flashes up when hv itself has none (the daemon).
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.CombinedOutput()
	if err == nil || !running(pid) {
		return nil
	}
	return fmt.Errorf("platform: taskkill %d: %w: %s", pid, err, out)
}

// running reports whether pid names a process that has not exited.
func running(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// ERROR_INVALID_PARAMETER is "no such process". Anything else (access
		// denied) means it exists, and taskkill's failure is worth reporting.
		return err != windows.ERROR_INVALID_PARAMETER
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return true
	}
	const stillActive = 259 // STILL_ACTIVE
	return code == stillActive
}

func processAlive(pid int) bool { return running(pid) }
