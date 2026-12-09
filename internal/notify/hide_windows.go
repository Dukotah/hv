package notify

import (
	"os/exec"
	"syscall"
)

// createNoWindow keeps a console program from opening a window: the daemon
// has no console, so without it every toast would flash one.
const createNoWindow = 0x08000000

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
