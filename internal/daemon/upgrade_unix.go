//go:build !windows

package daemon

// upgrade_unix.go is the real thing: a daemon that replaces its own process
// image and keeps its agents.

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"syscall"

	"github.com/Dukotah/hv/internal/session"
)

// upgradeStartsNewProcess is false: execve keeps the pid.
const upgradeStartsNewProcess = false

func newUpgrader(cfg UpgradeConfig) Upgrader {
	if cfg.Exec == nil {
		cfg.Exec = syscall.Exec
	}
	return &reexecUpgrader{cfg: cfg}
}

// reexecUpgrader hands the daemon's panes to a new image of itself with execve.
type reexecUpgrader struct{ cfg UpgradeConfig }

func (u *reexecUpgrader) Supported() (bool, string) {
	if u.cfg.Source == nil {
		return false, ErrNoUpgrader.Error() +
			": it has no session manager to hand panes from, so there is nothing to carry across a restart"
	}
	return true, ""
}

// Upgrade prepares the handoff and execs.
//
// # What happens to the listener, and why it is not passed on
//
// Nothing explicit. The control socket, like every descriptor Go opens, is
// close-on-exec, so it closes at exactly the instant the new image starts and
// not a moment before. That is the whole argument:
//
//   - The daemon keeps serving normally right up to the exec. There is no
//     window where it is bound but not answering.
//   - An exec that FAILS has not disturbed the listener at all, so the abort
//     path is complete — no rebind, no race with another daemon claiming the
//     endpoint while this one is between sockets.
//   - Go's unix listener unlinks its socket file on Close, and we never Close
//     it, so the path survives for the new image to take over through the
//     transport's ordinary stale-socket logic (probe dial, refused, unlink,
//     bind). Passing the fd instead would mean a second, divergent bind path in
//     Transport that nothing else uses and that Windows could not have.
//
// The cost is a gap of a few milliseconds in which a client dialling gets
// "connection refused" and must retry. That is the same gap a client already
// handles when it starts the daemon itself, and it is a far better trade than
// an endpoint whose ownership is ambiguous while a process is mid-exec.
//
// Attached clients are dropped for the same close-on-exec reason, which is the
// documented contract: a client is cheap, a pane is not.
func (u *reexecUpgrader) Upgrade(context.Context) error {
	if ok, why := u.Supported(); !ok {
		return fmt.Errorf("%w: %s", ErrUpgradeUnsupported, why)
	}

	exe := u.cfg.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return fmt.Errorf("daemon: upgrade: cannot find my own binary: %w", err)
		}
	}
	argv := u.cfg.Args
	if len(argv) == 0 {
		argv = os.Args
	}
	env := u.cfg.Env
	if len(env) == 0 {
		env = os.Environ()
	}

	// Resolving the binary BEFORE quiescing keeps the common failure — someone
	// deleted or broke the binary mid-upgrade — on the side of the fence where
	// nothing has been disturbed yet.
	if _, err := os.Stat(exe); err != nil {
		return fmt.Errorf("daemon: upgrade: %s is not runnable: %w", exe, err)
	}

	h, files, err := u.cfg.Source.PrepareHandoff()
	if err != nil {
		return fmt.Errorf("daemon: upgrade: %w", err)
	}
	// From here the Manager is quiesced: every path out either execs or aborts.
	abort := func(cause error) error {
		if aerr := u.cfg.Source.AbortHandoff(); aerr != nil {
			return fmt.Errorf("%w (and restoring the panes afterwards failed: %v)", cause, aerr)
		}
		return cause
	}

	hf, err := writeHandoffFD(h)
	if err != nil {
		return abort(fmt.Errorf("daemon: upgrade: %w", err))
	}
	hfd, err := inheritableFD(hf)
	if err != nil {
		_ = hf.Close()
		return abort(fmt.Errorf("daemon: upgrade: %w", err))
	}

	env = append(stripHandoffEnv(env),
		session.HandoffFDEnv+"="+strconv.Itoa(hfd),
		session.HandoffPIDEnv+"="+strconv.Itoa(os.Getpid()),
	)

	// The files must still be open when execve runs: the handoff names them by
	// descriptor number, and a garbage collector that finalised one would hand
	// the new image a closed fd or, worse, one the runtime has since reused.
	err = u.cfg.Exec(exe, argv, env)
	runtime.KeepAlive(files)
	runtime.KeepAlive(hf)
	if err == nil {
		// Only an injected Exec can get here. A real execve either replaces the
		// image or fails; reporting success would leave a quiesced daemon.
		return abort(fmt.Errorf("daemon: upgrade: exec returned without replacing the process image"))
	}
	_ = hf.Close()
	return abort(fmt.Errorf("daemon: upgrade: exec %s: %w", exe, err))
}

// writeHandoffFD puts the handoff in an UNLINKED temp file and returns its
// descriptor, rewound.
//
// Unlinked, and in the user's own runtime directory, because a handoff carries
// every pane's grid — which is to say the visible transcript of whatever the
// user's agents were doing. On disk under a name it would be readable by
// anything that got there first and would outlive a crash; as an unlinked
// descriptor it exists only for the processes holding it and disappears when
// they let go. Passing it as an environment variable instead was the other
// option and is worse: argv and environ are world-readable on many systems and
// a few busy panes overrun the per-variable size limit.
func writeHandoffFD(h *session.Handoff) (*os.File, error) {
	blob, err := session.EncodeHandoff(h)
	if err != nil {
		return nil, err
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	f, err := os.CreateTemp(dir, "hv-handoff-")
	if err != nil {
		return nil, fmt.Errorf("create handoff file: %w", err)
	}
	// Unlink immediately: from here the only way to this data is a descriptor.
	_ = os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("tighten handoff file: %w", err)
	}
	if _, err := f.Write(blob); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write handoff: %w", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("rewind handoff: %w", err)
	}
	return f, nil
}

// inheritableFD clears close-on-exec and reports the descriptor number.
//
// Through SyscallConn().Control rather than Fd(), for the reason
// session.inheritable gives: Fd() takes the file out of the runtime poller.
func inheritableFD(f *os.File) (int, error) {
	sc, err := f.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("handoff descriptor: %w", err)
	}
	var (
		num  int
		ferr error
	)
	if cerr := sc.Control(func(fd uintptr) {
		num = int(fd)
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFD, 0)
		if errno != 0 {
			ferr = errno
			return
		}
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, flags&^syscall.FD_CLOEXEC); errno != 0 {
			ferr = errno
		}
	}); cerr != nil {
		return 0, fmt.Errorf("handoff descriptor: %w", cerr)
	}
	if ferr != nil {
		return 0, fmt.Errorf("handoff descriptor: clear close-on-exec: %w", ferr)
	}
	return num, nil
}

// stripHandoffEnv removes any handoff variables already in the environment, so
// a chain of upgrades cannot leave a stale descriptor number behind.
func stripHandoffEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		switch {
		case hasKey(kv, session.HandoffFDEnv), hasKey(kv, session.HandoffPIDEnv):
			continue
		default:
			out = append(out, kv)
		}
	}
	return out
}

func hasKey(kv, key string) bool {
	return len(kv) > len(key) && kv[:len(key)] == key && kv[len(key)] == '='
}
