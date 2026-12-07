//go:build windows

package daemon

import "os"

// removeEndpoint is a no-op: a named pipe has no filesystem entry to unlink,
// and it disappears when its last server instance handle closes.
func removeEndpoint(Endpoint) {}

func serverPID() int { return os.Getpid() }
