//go:build !windows

package session

import (
	"fmt"
	"io"
	"os"
	"strconv"
)

// handoffFromEnv reads the handoff this image was exec'd with, if any.
//
// It unsets both variables FIRST, before anything can fail. They must not
// survive into a pane's environment: an agent that inherited HV_HANDOFF_FD
// would pass it to anything it spawned, and a `hv daemon` started from inside a
// pane would try to adopt descriptors it does not have. The pid guard would
// catch that, but not leaking it is better than relying on the guard.
func handoffFromEnv() (*Handoff, error) {
	fdStr, ok := os.LookupEnv(HandoffFDEnv)
	pidStr := os.Getenv(HandoffPIDEnv)
	_ = os.Unsetenv(HandoffFDEnv)
	_ = os.Unsetenv(HandoffPIDEnv)
	if !ok || fdStr == "" {
		return nil, ErrNoHandoff
	}
	fd, err := strconv.Atoi(fdStr)
	if err != nil || fd <= 2 {
		return nil, fmt.Errorf("session: %s=%q is not an inherited descriptor", HandoffFDEnv, fdStr)
	}
	f := os.NewFile(uintptr(fd), "hv-handoff")
	if f == nil {
		return nil, fmt.Errorf("session: %s=%d is not open", HandoffFDEnv, fd)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("session: rewind handoff: %w", err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("session: read handoff: %w", err)
	}
	h, err := DecodeHandoff(b)
	if err != nil {
		return nil, err
	}
	// The pid guard runs after the version check, because a handoff we do not
	// understand is a worse problem than one that is not ours and should be
	// reported as the version problem it is.
	if want := strconv.Itoa(h.PID); pidStr != want || h.PID != os.Getpid() {
		return nil, fmt.Errorf("%w: prepared in %d, running as %d", ErrHandoffForeign, h.PID, os.Getpid())
	}
	return h, nil
}
