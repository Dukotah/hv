//go:build windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// windowsTransport is the named-pipe control transport.
//
// Phase 2a shipped this file as a typed stub: the standard library cannot
// create a named pipe server instance (net.Listen has no "npipe" network, and
// os.OpenFile on `\\.\pipe\...` can open an existing pipe but not create one —
// that needs NtCreateNamedPipeFile/CreateNamedPipeW with a SECURITY_ATTRIBUTES
// and overlapped I/O wired into Go's netpoller), and that lane could not add a
// module. github.com/Microsoft/go-winio is present now, so the stub is closed.
//
// go-winio hands back a real net.Listener and real net.Conn values, so nothing
// above [Transport] changed: the server, the client, the codec and the verb
// table are byte-identical on both platforms. That is the payoff of the seam —
// the Windows gap was one file, and so is the fix.
//
// Parity with transport_unix.go, item by item:
//
//   - Security. Unix: 0600 socket in a 0700 directory. Here: an explicit,
//     PROTECTED DACL granting only the calling account and SYSTEM. See
//     [controlPipeSDDL] for the reasoning; the default go-winio ACL is NOT used.
//   - Single instance. Unix: a successful probe dial means ErrAlreadyRunning.
//     Same here, and the kernel backs it up — go-winio creates the first
//     instance with FILE_CREATE, which fails rather than stealing a live pipe,
//     so the probe/bind race is closed by the OS rather than by our timing.
//   - Stale takeover. Unix has to unlink a corpse socket. A pipe has no
//     filesystem entry and is reference-counted by the kernel: when the owning
//     process dies — including under TerminateProcess, the Windows SIGKILL —
//     every handle closes and the name disappears. Takeover after a crash is
//     therefore automatic, and [windowsTransport.Listen] documents that rather
//     than pretending to do work.
//   - Graceful shutdown, per-connection contexts, concurrent clients. All of
//     that lives in server.go and is transport-agnostic; what this file owes it
//     is a listener whose Close unblocks Accept with net.ErrClosed (go-winio's
//     ErrPipeListenerClosed *is* net.ErrClosed, which is the error the accept
//     loop already treats as a clean stop) and a pipe that accepts more than
//     one simultaneous client (go-winio's listener routine keeps a fresh
//     instance pending at all times, and the instance count is unlimited).
//
// WHAT IS VERIFIED AND WHAT IS NOT: this file is compile-verified for
// GOOS=windows and its logic is unit-tested on every platform through the pure
// helpers in pipename.go. The Win32 calls themselves are NOT executed in hv's
// Linux/WSL development loop — WSL is a Linux kernel and exercises
// transport_unix.go. transport_windows_test.go holds the runtime tests; they are
// behind the same build tag and run the first time anyone builds on real
// Windows.
type windowsTransport struct {
	// sddl overrides the descriptor derived from the process token. Only tests
	// set it, and only to assert the descriptor that lands on a live pipe.
	sddl string
}

func defaultTransport() Transport { return windowsTransport{} }

// Name implements [Transport].
func (windowsTransport) Name() string { return "npipe" }

// pipeDialTimeout bounds a dial whose caller supplied no deadline.
//
// This is not decoration. go-winio retries ERROR_PIPE_BUSY in a 10ms loop
// until the context is done, so a context.Background() dial against a pipe
// whose every instance is busy would block forever, where the Unix side fails
// in microseconds with ECONNREFUSED. The transport contract says Dial MUST
// honour ctx; it says nothing about hanging when the caller forgot to set one.
const pipeDialTimeout = 2 * time.Second

// pipeProbeTimeout bounds the "is somebody already there?" dial in Listen. It
// matches the Unix side's 500ms exactly.
const pipeProbeTimeout = 500 * time.Millisecond

// pipeBufferSize is the kernel-side ring for each direction. The protocol is
// length-prefixed JSON frames carrying terminal grids; 64 KiB keeps a snapshot
// fetch from round-tripping through the scheduler a hundred times, and is small
// enough that non-paged pool per instance stays irrelevant.
const pipeBufferSize = 64 << 10

// Listen implements [Transport].
//
// Order of operations, and why:
//
//  1. Validate the name, so a caller cannot talk us into opening something
//     that is not a local pipe.
//  2. Build the security descriptor FIRST and fail if we cannot. A pipe with
//     the wrong DACL is worse than no pipe: it is a control channel into the
//     user's agents. There is no "listen insecurely" fallback, by design.
//  3. Probe for a live owner, so the common "daemon already running" case gets
//     [ErrAlreadyRunning] and not a raw Win32 error.
//  4. Create the pipe. If step 3 missed a racing daemon, FILE_CREATE fails and
//     we map that to [ErrAlreadyRunning] too, because the pipe we would have
//     stolen is somebody's live control channel.
func (t windowsTransport) Listen(ctx context.Context, ep Endpoint) (net.Listener, error) {
	if ep.Addr == "" {
		return nil, errors.New("daemon: empty endpoint")
	}
	if err := validatePipeName(ep.Addr); err != nil {
		return nil, err
	}
	// winio.ListenPipe takes no context, so the only place ctx can be honoured
	// on the create path is here. Without this check a cancelled caller still
	// gets a live pipe, which the Unix side (lc.Listen(ctx, ...)) never does.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("daemon: listen on %s: %w", ep.Addr, err)
	}
	sddl, err := t.securityDescriptor()
	if err != nil {
		return nil, err
	}
	if err := t.clearStale(ctx, ep); err != nil {
		return nil, err
	}
	ln, err := winio.ListenPipe(ep.Addr, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		InputBufferSize:    pipeBufferSize,
		OutputBufferSize:   pipeBufferSize,
	})
	if err != nil {
		if isPipeTaken(err) {
			return nil, fmt.Errorf("%w: %s", ErrAlreadyRunning, ep.Addr)
		}
		return nil, fmt.Errorf("daemon: listen on %s: %w", ep.Addr, err)
	}
	return ln, nil
}

// clearStale is the Windows analogue of the Unix stale-socket sweep, and its
// body is short for a reason that is worth writing down rather than leaving as
// an absence: there is nothing to unlink.
//
//   - probe dial succeeds  => an owner is alive  => [ErrAlreadyRunning].
//   - nothing is there     => the previous owner (if any) is dead and the name
//     is already gone, because the pipe object is destroyed when the last
//     server handle closes. Bind.
//   - the dial fails some *other* way — ERROR_ACCESS_DENIED, or the owner
//     check in [windowsTransport.Dial] rejecting the pipe, both of which mean
//     a pipe of this name exists and is not ours => REFUSE. That is the same
//     judgement transport_unix.go makes when the path exists and is not a
//     socket: an object we do not own is not ours to clear, and since the name
//     embeds the caller's own SID, another account holding it is a squatting
//     attempt, not a leftover.
//
// Refusing trades availability for integrity, deliberately: a local attacker
// who squats the name can stop the daemon starting, and will get a readable
// security error in the user's face for it. The alternative — bind anyway, or
// pick a different name and carry on — would hand that attacker a control
// channel into the user's agents, which is not a trade worth making.
func (t windowsTransport) clearStale(ctx context.Context, ep Endpoint) error {
	probeCtx, cancel := context.WithTimeout(ctx, pipeProbeTimeout)
	defer cancel()
	conn, err := t.Dial(probeCtx, ep)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("%w: %s", ErrAlreadyRunning, ep.Addr)
	}
	if errors.Is(err, ErrNotRunning) {
		return nil
	}
	// A cancelled *caller* context is not evidence about the endpoint; say so
	// rather than blaming the pipe.
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("daemon: listen on %s: %w", ep.Addr, cerr)
	}
	// The probe ran out of time on its own deadline. That is not "the endpoint
	// is unreadable": go-winio only loops when CreateFile keeps returning
	// ERROR_PIPE_BUSY, which the pipe file system reports when the name EXISTS
	// and has no free instance. A pipe nobody created fails instantly with
	// ERROR_FILE_NOT_FOUND, and a pipe whose DACL excludes us fails instantly
	// with ERROR_ACCESS_DENIED, so a timeout here is positive evidence of a
	// live owner and belongs under the single-instance rule.
	if errors.Is(err, context.DeadlineExceeded) || isPipeTaken(err) {
		return fmt.Errorf("%w: %s", ErrAlreadyRunning, ep.Addr)
	}
	return fmt.Errorf("daemon: %s exists and cannot be opened, refusing to bind over it: %w", ep.Addr, err)
}

// Dial implements [Transport].
//
// A missing pipe is reported as [ErrNotRunning] so callers can tell "no daemon,
// start one" from "the endpoint is broken, tell the user" — the same
// distinction the Unix side draws from ECONNREFUSED.
//
// After connecting, the pipe's owner is checked against the identity the
// endpoint name was derived from. The reason is a Windows-specific hole with no
// Unix twin: the pipe namespace has no filesystem permissions, so any local
// process can create `\\.\pipe\hv-<anyone's sid>` *before* the real daemon
// starts and then sit there collecting whatever clients send it. A 0700
// directory stops the equivalent trick on Unix; here the client has to check.
// This is a hardening, not a proof — the owner is read by name and could in
// principle be read from a different instance than the one we hold a handle to
// — but it turns a silent takeover into a failure the user sees.
func (t windowsTransport) Dial(ctx context.Context, ep Endpoint) (net.Conn, error) {
	if ep.Addr == "" {
		return nil, errors.New("daemon: empty endpoint")
	}
	if err := validatePipeName(ep.Addr); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("daemon: dial %s: %w", ep.Addr, err)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, pipeDialTimeout)
		defer cancel()
	}
	conn, err := winio.DialPipeContext(ctx, ep.Addr)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotRunning, ep.Addr)
		}
		return nil, fmt.Errorf("daemon: dial %s: %w", ep.Addr, err)
	}
	if err := verifyPipeOwner(ep.Addr); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// securityDescriptor returns the SDDL to stamp on the pipe. It fails rather
// than falling back to a permissive default; see [controlPipeSDDL].
func (t windowsTransport) securityDescriptor() (string, error) {
	if t.sddl != "" {
		return t.sddl, nil
	}
	sid, err := currentUserSID()
	if err != nil {
		return "", fmt.Errorf("daemon: resolve the current account SID for the control pipe DACL: %w", err)
	}
	return controlPipeSDDL(sid), nil
}

// currentUserSID returns the calling process's account SID in string form.
// GetCurrentProcessToken returns a pseudo-handle, so there is nothing to close.
func currentUserSID() (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	return u.User.Sid.String(), nil
}

// ownerQueryAttempts and ownerQueryBackoff bound the retry below.
const (
	ownerQueryAttempts = 40
	ownerQueryBackoff  = 25 * time.Millisecond
)

// pipeOwnerInfo reads a pipe's owner, retrying while Windows says every
// instance is busy.
//
// This retry is not defensive padding, it is the difference between hv working
// on Windows and not working at all. Reading a named pipe's security
// information BY NAME has to open the object, and opening a pipe with no
// instance in a listening state fails with ERROR_PIPE_BUSY. The daemon's accept
// loop keeps one instance pending at a time, so this query and the dial that
// follows it contend for the same instance: the query claims it, and the dial
// arrives in the window before the loop has posted the next one. Every hv
// command after the first failed that way, and because the failure surfaces as
// "cannot read the owner, refusing to trust it", it read as a security refusal
// rather than a race.
//
// Busy is evidence the pipe EXISTS and is momentarily claimed, which is the one
// error here that says nothing about trust. Every other error still refuses,
// and a squatter cannot turn a failed owner read into a pass by being busy: the
// retry ends in the same refusal if the owner never becomes readable.
func pipeOwnerInfo(name string) (*windows.SECURITY_DESCRIPTOR, error) {
	var last error
	for attempt := 0; attempt < ownerQueryAttempts; attempt++ {
		sd, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
		if err == nil {
			return sd, nil
		}
		last = err
		if !isPipeBusy(err) {
			return nil, err
		}
		time.Sleep(ownerQueryBackoff)
	}
	return nil, last
}

// isPipeBusy reports whether an error is ERROR_PIPE_BUSY, however it is
// wrapped. The numeric code is matched as well as the typed errno because this
// error arrives from two different layers (the security API and go-winio's
// create path) which do not wrap it the same way.
func isPipeBusy(err error) bool {
	if errors.Is(err, windows.ERROR_PIPE_BUSY) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.Errno(windows.ERROR_PIPE_BUSY)
	}
	return false
}

// verifyPipeOwner fails unless the named pipe is owned by the calling account
// or by SYSTEM. SYSTEM is accepted because a service-hosted daemon legitimately
// runs as SYSTEM and its pipe is owned accordingly; anything else is refused.
func verifyPipeOwner(name string) error {
	sd, err := pipeOwnerInfo(name)
	if err != nil {
		return fmt.Errorf("daemon: cannot read the owner of %s, refusing to trust it: %w", name, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("daemon: cannot read the owner of %s, refusing to trust it: %w", name, err)
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("daemon: cannot read the calling account: %w", err)
	}
	if owner.Equals(me.User.Sid) {
		return nil
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err == nil && owner.Equals(system) {
		return nil
	}
	// An elevated process does not own what it creates: Windows makes the
	// Administrators group the owner instead. So from an "Run as administrator"
	// terminal hv's own daemon looked like somebody else's and every command
	// refused to talk to it. Accepting that owner is only done when this
	// process is itself elevated — where any administrator could already do
	// anything to it, so the pipe's owner being one adds no trust that was not
	// already extended. An ordinary process still refuses it.
	if windows.GetCurrentProcessToken().IsElevated() {
		admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err == nil && owner.Equals(admins) {
			return nil
		}
	}
	return fmt.Errorf("daemon: %s is owned by %s, not by this account (%s) — refusing to use a control pipe somebody else created",
		name, owner.String(), me.User.Sid.String())
}

// isPipeTaken reports whether a ListenPipe failure means somebody else holds
// the name, in which case Listen owes its caller [ErrAlreadyRunning].
//
// The classification table is [pipeNameTakenCode], in pipename.go, where it is
// unit-tested on every platform. This function is only the extraction, and the
// extraction is where the first version of this lane was wrong: go-winio's
// create path returns `*os.PathError` wrapping a
// [golang.org/x/sys/windows.NTStatus], which is NOT a syscall.Errno and has no
// Is method, so `errors.Is(err, windows.ERROR_ACCESS_DENIED)` matched nothing
// at all on the one path that matters. Both error vocabularies are unwrapped
// explicitly, with errors.As rather than errors.Is, because the comparison has
// to happen on the numeric code and not on the Go type.
func isPipeTaken(err error) bool {
	var st windows.NTStatus
	if errors.As(err, &st) && pipeNameTakenCode(uint32(st)) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && pipeNameTakenCode(uint32(errno)) {
		return true
	}
	return false
}

// defaultEndpoint returns `\\.\pipe\hv-<sid>`, the Windows counterpart of
// `$XDG_RUNTIME_DIR/hv/hv.sock`. The SID comes from the process token.
//
// There is deliberately no fallback. An earlier version of this function fell
// back to the USERNAME environment variable so that `hv` could still print
// something, and that was a hole, not a convenience: sanitizePipeID turns an
// empty or unusable USERNAME into the literal "default", so two accounts on one
// machine would both resolve to `\\.\pipe\hv-default` — precisely the shared
// control channel [Transport] promises cannot happen, handed out with a nil
// error so that nothing upstream could notice. The identity is the security
// boundary here; if it cannot be established, the honest answer is an error.
func defaultEndpoint() (Endpoint, error) {
	sid, err := currentUserSID()
	if err != nil {
		return Endpoint{}, fmt.Errorf("daemon: resolve this account's SID for the control pipe name: %w", err)
	}
	if sid == "" {
		return Endpoint{}, errors.New("daemon: the process token reported an empty account SID; refusing to use a control pipe name that is not per-account")
	}
	return Endpoint{Addr: pipeNameFor(sid + instanceSuffix())}, nil
}

// lookupEndpoint is defaultEndpoint: naming a pipe creates nothing.
func lookupEndpoint() (Endpoint, error) { return defaultEndpoint() }
