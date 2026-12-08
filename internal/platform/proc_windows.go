//go:build windows

package platform

import (
	"os/exec"
	"strconv"
	"syscall"
)

// Win32 process-creation flags (winbase.h). Declared locally so the package needs no
// golang.org/x/sys/windows dependency.
const (
	createNewProcessGroup = 0x00000200
	createNoWindow        = 0x08000000
)

// detachedSysProcAttr gives the child its own process group so a console-close on the parent
// doesn't take the worker down with it, and so the tree is addressable by taskkill.
func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

// killProcessTree uses `taskkill /F /T` to force-kill pid and every descendant. Windows has
// no process-group signal, so this is the supported way to reap a spawned tree. CreateNoWindow
// keeps a console window from flashing when the caller has no console of its own.
func killProcessTree(pid int) error {
	cmd := exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return cmd.Run()
}
