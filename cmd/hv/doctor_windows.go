//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// consoleVT reports whether stdout's console has virtual terminal processing
// on right now. It only reads the mode. known is false when stdout is not a
// console (redirected to a file or a pipe).
func consoleVT() (vt, known bool) {
	var mode uint32
	if err := windows.GetConsoleMode(windows.Handle(os.Stdout.Fd()), &mode); err != nil {
		return false, false
	}
	return mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0, true
}
