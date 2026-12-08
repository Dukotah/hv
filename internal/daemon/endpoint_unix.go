//go:build !windows

package daemon

import "os"

func removeEndpoint(ep Endpoint) {
	if ep.Addr != "" {
		_ = os.Remove(ep.Addr)
	}
}

func serverPID() int { return os.Getpid() }
