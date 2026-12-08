//go:build darwin

package awake

import (
	"fmt"
	"io"
	"os"
	"os/exec"
)

// newInhibitor holds via caffeinate. The flags:
//
//	-i  prevent idle SYSTEM sleep (what we want)
//	-m  prevent idle disk sleep, so a long build is not stalled mid-write
//	-s  prevent system sleep on AC power
//	-w  wait for the given pid to exit, then exit
//
// Deliberately NOT -d: that prevents DISPLAY sleep, which is not what was asked
// for. Agents working is not a reason to burn the screen.
//
// -w os.Getpid() is the lifetime binding: caffeinate exits when hv exits, even
// if hv was SIGKILLed, so the assertion cannot be orphaned.
func newInhibitor(cfg Config) Inhibitor {
	path, err := exec.LookPath("caffeinate")
	if err != nil {
		return Unsupported("caffeinate (not found)")
	}
	return newProcInhibitor(spec{
		Name:       "caffeinate",
		Lifetime:   "caffeinate -w <hv pid>: it waits on our pid and exits when we do, SIGKILL included",
		StartGrace: defaultStartGrace,
		Build: func(reason string) (*exec.Cmd, io.Closer, error) {
			cmd := exec.Command(path, "-i", "-m", "-s", "-w", fmt.Sprint(os.Getpid()))
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
			return cmd, nil, nil
		},
	})
}
