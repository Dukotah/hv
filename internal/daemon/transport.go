package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
)

// Transport abstracts the local IPC mechanism.
//
// There are exactly two implementations and both ship:
//
//   - Unix (and WSL, and macOS): a unix-domain socket, 0600 inside a 0700
//     directory. transport_unix.go.
//   - Windows: a named pipe at `\\.\pipe\hv-<sid>` over
//     github.com/Microsoft/go-winio, with an explicit protected DACL granting
//     only the calling account and SYSTEM. transport_windows.go.
//
// Everything above this interface is platform-neutral: the server, the client,
// the codec and the verb set do not know which transport they are on. That is
// the whole reason the seam exists — closing the Windows gap touched one file
// plus its tests, and changed neither this interface nor a single caller.
//
// The two are deliberately predictable in the same way. One endpoint per user
// (uid on Unix, account SID on Windows) so that two people on one machine
// cannot collide or be made to share a control channel; one owner at a time,
// decided by a probe dial rather than by the presence of a file; and in both
// cases the access-control decision is made before the endpoint exists and has
// no permissive fallback, because whoever can write to this channel can type
// into the user's coding agents.
type Transport interface {
	// Name identifies the transport in errors and logs.
	Name() string
	// Listen binds ep and returns a listener. It is responsible for socket
	// hygiene: directory permissions, socket permissions, and stale-socket
	// takeover. An endpoint whose owner is alive MUST produce
	// [ErrAlreadyRunning] rather than stealing it.
	Listen(ctx context.Context, ep Endpoint) (net.Listener, error)
	// Dial connects to ep. It MUST honour ctx.
	Dial(ctx context.Context, ep Endpoint) (net.Conn, error)
}

// Endpoint is where the daemon listens. One field, because both a socket path
// and a pipe name are a single string; keeping it a struct means adding a
// Windows security descriptor later is not a signature change.
type Endpoint struct {
	// Addr is a filesystem path on Unix, or a pipe name like
	// `\\.\pipe\hv-<sid>` on Windows. The Windows side validates it before it
	// reaches Win32 (see validatePipeName), so a caller cannot talk the
	// transport into opening something that is not a local pipe.
	Addr string
}

// String returns the address.
func (e Endpoint) String() string { return e.Addr }

// Transport errors.
var (
	// ErrTransportUnsupported means this platform has no implementation. No
	// shipped transport returns it any more — Windows did until the named-pipe
	// implementation landed — and it is kept as the typed answer for any future
	// platform that reaches [DefaultTransport] without one, so that the failure
	// is a readable sentinel rather than a nil listener.
	ErrTransportUnsupported = errors.New("daemon: control transport is not implemented on this platform")
	// ErrAlreadyRunning means another daemon owns the endpoint. This is the
	// single-instance guarantee, and it is enforced by *successfully pinging*
	// the existing socket, not by the presence of a file.
	ErrAlreadyRunning = errors.New("daemon: another hv daemon is already listening on this endpoint")
	// ErrNotRunning means nothing is listening.
	ErrNotRunning = errors.New("daemon: no hv daemon is listening on this endpoint")
)

// DefaultTransport returns this platform's transport: a unix socket on
// Unix-likes, a named pipe on Windows. It never returns nil, so callers need no
// platform check.
func DefaultTransport() Transport { return defaultTransport() }

// DefaultEndpoint returns the conventional endpoint for the current user,
// creating any directory it needs with restrictive permissions.
func DefaultEndpoint() (Endpoint, error) { return defaultEndpoint() }

// LookupEndpoint is the address [DefaultEndpoint] returns, without its side
// effects: on Unix it neither creates nor tightens the socket directory. `hv
// doctor` uses it, so that what it inspects is what was there, not what
// DefaultEndpoint just made.
func LookupEndpoint() (Endpoint, error) { return lookupEndpoint() }

// InstanceEnv names a SECOND, separate daemon for the same user.
//
// Without it there is exactly one daemon per account, which is right for use
// and wrong for development: the only way to try a new build was to replace the
// daemon that was holding your live agents. With HV_INSTANCE=dev every hv
// command in that shell talks to (and autostarts) its own daemon, on its own
// endpoint, and the real one is never touched.
//
// It is a suffix on the per-user endpoint, never a replacement for it: the
// account's SID (or uid directory) is still in the name and the same
// permissions still apply, so an instance name cannot point hv at somebody
// else's control channel.
const InstanceEnv = "HV_INSTANCE"

// instanceSuffix returns "" for the default daemon, or "-<name>" with the name
// reduced to characters that are safe in both a pipe name and a file name.
func instanceSuffix() string {
	raw := strings.TrimSpace(os.Getenv(InstanceEnv))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 32 {
			break
		}
	}
	return "-" + b.String()
}
