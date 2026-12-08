//go:build !windows

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Dukotah/hv/internal/testsock"
)

// testEndpoint returns a private control endpoint for one test.
//
// It exists in two platform flavours (see testendpoint_windows_test.go) so that
// server_test.go and regression_test.go — which are about the server, the codec
// and the lifecycle, none of which care what the transport is — run unchanged on
// both platforms. Before the named-pipe transport existed those tests could only
// ever run on Unix; hard-coding a socket path in them would have kept it that
// way.
func testEndpoint(t *testing.T) Endpoint {
	t.Helper()
	return Endpoint{Addr: testsock.Path(t, "hv.sock")}
}

// assertEndpointIsPrivate fails unless nobody but this user can reach the
// control endpoint. Whoever can write to it can type into the user's coding
// agents, so this is the single most load-bearing assertion in the package.
//
// On Unix that means the permission bits, on both the socket and its directory.
func assertEndpointIsPrivate(t *testing.T, ep Endpoint) {
	t.Helper()
	fi, err := os.Stat(ep.Addr)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a socket: mode %v", ep.Addr, fi.Mode())
	}
	if perm := fi.Mode().Perm(); perm != socketMode {
		t.Errorf("socket mode %o, want exactly %o; a control socket is a remote keyboard for the user's agents", perm, socketMode)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("socket mode %o is group/world accessible", perm)
	}
	// The directory must not be group- or world-WRITABLE, because a writable
	// directory lets somebody else replace the socket even when its own bits
	// are tight. Readability of the directory is not asserted here: this is a
	// test's temp directory (testsock.Dir), whose mode belongs to the test harness and
	// the filesystem (on a WSL /mnt/c DrvFs mount it is 0755 no matter what
	// Go asks for). hv's own promise about the directory it creates is pinned
	// separately, against defaultEndpoint, in
	// TestDefaultEndpointDirIsNotWorldAccessible.
	di, err := os.Stat(filepath.Dir(ep.Addr))
	if err != nil {
		t.Fatal(err)
	}
	if perm := di.Mode().Perm(); perm&0o022 != 0 {
		t.Errorf("socket dir mode %o is group/world writable", perm)
	}
}

// assertEndpointIsGone checks that a shut-down daemon left nothing behind. On
// Unix the socket file must be unlinked; the acceptance criterion in
// docs/ROADMAP.md §2a ("removes its socket") is literally about this.
func assertEndpointIsGone(t *testing.T, ep Endpoint) {
	t.Helper()
	if _, err := os.Stat(ep.Addr); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket survived shutdown: %v", err)
	}
}

// assertEndpointStillExists checks that an endpoint we expect to be live has not
// been removed. On Unix that is a real filesystem question: the bug it guards is
// a daemon that lost the single-instance race unlinking the winner's socket.
func assertEndpointStillExists(t *testing.T, ep Endpoint) {
	t.Helper()
	if _, err := os.Lstat(ep.Addr); err != nil {
		t.Fatalf("the live daemon's socket was removed: %v", err)
	}
}
