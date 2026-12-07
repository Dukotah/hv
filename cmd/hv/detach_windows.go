package main

import (
	"os/exec"
	"syscall"
)

// Windows creation flags, from winbase.h. Named here rather than imported so
// this file needs nothing outside the standard library.
const (
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
	createNoWindow        = 0x08000000
)

// detach starts the daemon outside this console.
//
// DETACHED_PROCESS is the one that matters: a child sharing our console dies
// with it, and CREATE_NEW_PROCESS_GROUP additionally stops a ctrl-c in this
// window from being delivered to the daemon's panes. CREATE_NO_WINDOW keeps a
// console window from flashing up when hv is launched from a GUI.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNewProcessGroup | detachedProcess | createNoWindow,
	}
}
