//go:build !windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// unixTransport is the unix-domain-socket control transport.
type unixTransport struct{}

func defaultTransport() Transport { return unixTransport{} }

// Name implements [Transport].
func (unixTransport) Name() string { return "unix" }

// socketDirMode is 0700: the control socket lets its holder write bytes into
// the user's agent sessions, which is as good as typing at their keyboard. The
// directory, not just the socket, carries the restriction, because some systems
// ignore permission bits on the socket inode itself.
const socketDirMode os.FileMode = 0o700

// socketMode is 0600 for the same reason, belt and braces.
const socketMode os.FileMode = 0o600

// defaultEndpoint prefers $XDG_RUNTIME_DIR (per-user, tmpfs, cleaned on logout)
// and falls back to a uid-qualified directory under the system temp dir. The
// uid is in the path so that two users on one machine cannot collide, and so
// that a hostile user cannot pre-create another user's socket directory.
func defaultEndpoint() (Endpoint, error) {
	dir := socketDir()
	if err := os.MkdirAll(dir, socketDirMode); err != nil {
		return Endpoint{}, fmt.Errorf("daemon: create socket dir: %w", err)
	}
	// MkdirAll leaves an existing directory's mode alone, so tighten it.
	if err := os.Chmod(dir, socketDirMode); err != nil {
		return Endpoint{}, fmt.Errorf("daemon: tighten socket dir: %w", err)
	}
	return Endpoint{Addr: filepath.Join(dir, "hv"+instanceSuffix()+".sock")}, nil
}

// socketDir is the directory defaultEndpoint uses, without creating it.
func socketDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "hv")
	}
	return filepath.Join(os.TempDir(), "hv-"+strconv.Itoa(os.Getuid()))
}

func lookupEndpoint() (Endpoint, error) {
	return Endpoint{Addr: filepath.Join(socketDir(), "hv"+instanceSuffix()+".sock")}, nil
}

// Listen implements [Transport].
//
// Stale-socket takeover: a daemon that was SIGKILLed leaves its socket file
// behind, and the next start must reclaim it. The only safe test for "is it
// stale" is to try connecting:
//
//   - connect succeeds  => an owner is alive  => [ErrAlreadyRunning].
//   - connect refused   => nobody is listening => remove the file and bind.
//   - path is not a socket => refuse, because unlinking an arbitrary file the
//     user happens to have at that path is not ours to do.
//
// Checking for a pidfile instead would race, and a lock file would just move
// the same staleness problem somewhere else.
func (t unixTransport) Listen(ctx context.Context, ep Endpoint) (net.Listener, error) {
	if ep.Addr == "" {
		return nil, errors.New("daemon: empty endpoint")
	}
	if err := checkSocketPath(ep.Addr); err != nil {
		return nil, err
	}
	if err := t.clearStale(ctx, ep); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", ep.Addr)
	if err != nil {
		return nil, fmt.Errorf("daemon: listen on %s: %w", ep.Addr, err)
	}
	if err := os.Chmod(ep.Addr, socketMode); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("daemon: chmod socket: %w", err)
	}
	return ln, nil
}

func (t unixTransport) clearStale(ctx context.Context, ep Endpoint) error {
	fi, err := os.Lstat(ep.Addr)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: stat socket: %w", err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("daemon: %s exists and is not a socket", ep.Addr)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	conn, derr := t.Dial(probeCtx, ep)
	if derr == nil {
		_ = conn.Close()
		return fmt.Errorf("%w: %s", ErrAlreadyRunning, ep.Addr)
	}
	// Nothing answered: the socket is a corpse. Remove it.
	if err := os.Remove(ep.Addr); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("daemon: remove stale socket: %w", err)
	}
	return nil
}

// Dial implements [Transport]. A refused connection is reported as
// [ErrNotRunning] so callers can distinguish "no daemon" (start one) from "the
// socket is broken" (tell the user).
func (unixTransport) Dial(ctx context.Context, ep Endpoint) (net.Conn, error) {
	if ep.Addr == "" {
		return nil, errors.New("daemon: empty endpoint")
	}
	if err := checkSocketPath(ep.Addr); err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", ep.Addr)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isConnRefused(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotRunning, ep.Addr)
		}
		return nil, fmt.Errorf("daemon: dial %s: %w", ep.Addr, err)
	}
	return conn, nil
}

// maxSocketPath is the longest socket path the kernel accepts: sun_path less
// its terminator, so 103 bytes on macOS and the BSDs and 107 on Linux (which
// would take 108 unterminated; one byte of caution costs nothing).
var maxSocketPath = len(syscall.RawSockaddrUnix{}.Path) - 1

// checkSocketPath refuses a path that cannot fit in sockaddr_un, by name.
//
// The kernel's own answer is EINVAL, which surfaced as "bind: invalid
// argument" — true, and useless to someone whose $TMPDIR is the reason. hv
// does not quietly move the socket somewhere shorter instead: the endpoint is
// how every client finds its daemon, and a path that depends on which fallback
// fired is a second daemon waiting to happen (or, worse, a test landing on the
// user's real one). Default paths fit with room to spare — on macOS
// /var/folders/xx/<28>/T/hv-<uid>/hv-<32-byte instance>.sock is under 100
// bytes — so this fires only for an unusually long TMPDIR or XDG_RUNTIME_DIR.
func checkSocketPath(addr string) error {
	if len(addr) <= maxSocketPath {
		return nil
	}
	return fmt.Errorf("daemon: socket path %s is too long for a unix socket on %s (%d bytes, at most %d): "+
		"set TMPDIR or XDG_RUNTIME_DIR to a shorter directory, or use a shorter %s",
		addr, runtime.GOOS, len(addr), maxSocketPath, InstanceEnv)
}

func isConnRefused(err error) bool {
	var oe *net.OpError
	if errors.As(err, &oe) {
		// syscall.ECONNREFUSED without importing syscall into the happy path.
		return oe.Err != nil && oe.Err.Error() == "connect: connection refused"
	}
	return false
}
