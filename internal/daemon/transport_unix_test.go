//go:build !windows

package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/testsock"
)

func TestStaleSocketIsTakenOver(t *testing.T) {
	t.Parallel()
	ep := Endpoint{Addr: testsock.Path(t, "hv.sock")}
	tr := DefaultTransport()

	// Simulate a SIGKILLed daemon: a socket file with nobody behind it.
	ln, err := tr.Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false) // leave the corpse behind, as a crash would
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ep.Addr); err != nil {
		t.Fatalf("the stale socket was not left behind: %v", err)
	}

	ln2, err := tr.Listen(context.Background(), ep)
	if err != nil {
		t.Fatalf("stale socket was not taken over: %v", err)
	}
	defer ln2.Close()
	conn, err := tr.Dial(context.Background(), ep)
	if err != nil {
		t.Fatalf("dial after takeover: %v", err)
	}
	_ = conn.Close()
}

func TestLiveSocketIsNotStolen(t *testing.T) {
	t.Parallel()
	ep := Endpoint{Addr: testsock.Path(t, "hv.sock")}
	tr := DefaultTransport()
	ln, err := tr.Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// Something must be accepting for the probe to succeed.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	time.Sleep(20 * time.Millisecond)

	_, err = tr.Listen(context.Background(), ep)
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("err = %v, want ErrAlreadyRunning", err)
	}
}

// TestListenSetsRestrictiveSocketPermissions is the Unix half of the
// security-parity requirement. The old tests proved a connection worked; they
// did not prove the socket was private, and "it connected" is exactly the test
// that lets a world-writable control channel ship. Whoever can write to this
// socket can approve a tool call or type a prompt into the user's coding
// agents, so the bits are asserted exactly, not merely checked for the absence
// of one bad flag.
// Deliberately NOT t.Parallel(): the umask half of this test mutates
// process-global state. A parallel sibling creating a file inside the window
// between Umask(0) and the deferred restore would inherit the loosened mask,
// which is both a flaky failure and — worse — a flaky PASS for whichever test
// was supposed to be checking permissions.
func TestListenSetsRestrictiveSocketPermissions(t *testing.T) {
	dir := testsock.Dir(t)
	ep := Endpoint{Addr: filepath.Join(dir, "hv.sock")}
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	fi, err := os.Lstat(ep.Addr)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a socket: mode %v", ep.Addr, fi.Mode())
	}
	if perm := fi.Mode().Perm(); perm != socketMode {
		t.Errorf("socket mode = %o, want exactly %o", perm, socketMode)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("socket mode %o grants group or world access", perm)
	}

	// A umask cannot loosen it: Listen chmods after bind precisely so that a
	// permissive umask (0000 is not hypothetical — it is what some CI images
	// and some login shells set) cannot leave the socket 0666.
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	ep2 := Endpoint{Addr: filepath.Join(dir, "umask.sock")}
	ln2, err := DefaultTransport().Listen(context.Background(), ep2)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	fi2, err := os.Lstat(ep2.Addr)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi2.Mode().Perm(); perm != socketMode {
		t.Errorf("with umask 0: socket mode = %o, want %o", perm, socketMode)
	}
}

// TestDefaultEndpointDirIsNotWorldAccessible pins the directory half: some
// systems ignore the permission bits on a socket inode, which is why the
// containing directory carries the restriction too.
func TestDefaultEndpointDirIsNotWorldAccessible(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	ep, err := DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Dir(ep.Addr))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != socketDirMode {
		t.Fatalf("socket dir mode = %o, want exactly %o", perm, socketDirMode)
	}
}

func TestListenRefusesANonSocketPath(t *testing.T) {
	t.Parallel()
	path := testsock.Path(t, "hv.sock")
	if err := os.WriteFile(path, []byte("precious user data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DefaultTransport().Listen(context.Background(), Endpoint{Addr: path}); err == nil {
		t.Fatal("expected a refusal rather than unlinking a regular file")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the regular file was removed: %v", err)
	}
}

func TestDialNothingIsErrNotRunning(t *testing.T) {
	t.Parallel()
	ep := Endpoint{Addr: testsock.Path(t, "absent.sock")}
	if _, err := DefaultTransport().Dial(context.Background(), ep); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v, want ErrNotRunning", err)
	}
}

// TestASocketPathTooLongForSunPathIsRefusedByName: the kernel's answer to a
// path that does not fit sockaddr_un is EINVAL, which reached the user as
// "bind: invalid argument" with nothing to say that the cure is a shorter
// TMPDIR or HV_INSTANCE. On macOS, where $TMPDIR alone is ~50 bytes and the
// limit is 104, that is a real path, not a contrived one.
func TestASocketPathTooLongForSunPathIsRefusedByName(t *testing.T) {
	t.Parallel()
	dir := testsock.Dir(t)
	// One byte over: a path of exactly maxSocketPath bytes still binds.
	long := filepath.Join(dir, strings.Repeat("x", maxSocketPath-len(dir)-1-len(".sock")+1)+".sock")
	if len(long) != maxSocketPath+1 {
		t.Fatalf("test setup: path is %d bytes, want %d", len(long), maxSocketPath+1)
	}
	tr := DefaultTransport()
	for name, call := range map[string]func() error{
		"listen": func() error { _, err := tr.Listen(context.Background(), Endpoint{Addr: long}); return err },
		"dial":   func() error { _, err := tr.Dial(context.Background(), Endpoint{Addr: long}); return err },
	} {
		err := call()
		if err == nil || !strings.Contains(err.Error(), "too long") || !strings.Contains(err.Error(), "TMPDIR") {
			t.Errorf("%s: err = %v, want a too-long refusal that names the fix", name, err)
		}
		if errors.Is(err, ErrNotRunning) {
			t.Errorf("%s: a path that can never work must not read as \"no daemon\", or autostart loops on it", name)
		}
	}

	fits := filepath.Join(dir, strings.Repeat("y", maxSocketPath-len(dir)-1-len(".sock"))+".sock")
	ln, err := tr.Listen(context.Background(), Endpoint{Addr: fits})
	if err != nil {
		t.Fatalf("a %d-byte path is inside the limit and must bind: %v", len(fits), err)
	}
	_ = ln.Close()
}

func TestEmptyEndpointIsRejected(t *testing.T) {
	t.Parallel()
	tr := DefaultTransport()
	if _, err := tr.Listen(context.Background(), Endpoint{}); err == nil {
		t.Fatal("expected Listen to reject an empty endpoint")
	}
	if _, err := tr.Dial(context.Background(), Endpoint{}); err == nil {
		t.Fatal("expected Dial to reject an empty endpoint")
	}
}

// TestDefaultEndpointUsesXDGRuntimeDir runs entirely inside t.TempDir(): it
// overrides XDG_RUNTIME_DIR so nothing under the real $HOME or the real runtime
// dir is created or modified.
func TestDefaultEndpointUsesXDGRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv(InstanceEnv, "") // the default instance, whatever the caller's shell says
	ep, err := DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "hv", "hv.sock")
	if ep.Addr != want {
		t.Fatalf("endpoint = %q, want %q", ep.Addr, want)
	}
	if ep.String() != want {
		t.Fatalf("String() = %q", ep.String())
	}
	fi, err := os.Stat(filepath.Join(dir, "hv"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Fatalf("socket dir mode = %o, want 700", perm)
	}
	// Idempotent, and it tightens a loose existing directory.
	if err := os.Chmod(filepath.Join(dir, "hv"), 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := DefaultEndpoint(); err != nil {
		t.Fatal(err)
	}
	fi, _ = os.Stat(filepath.Join(dir, "hv"))
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Fatalf("a loose dir was not tightened: mode = %o", perm)
	}
}

func TestDefaultEndpointFallsBackToTemp(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv(InstanceEnv, "")
	t.Setenv("TMPDIR", t.TempDir())
	ep, err := DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(ep.Addr) != "hv.sock" {
		t.Fatalf("endpoint = %q", ep.Addr)
	}
	if got := filepath.Base(filepath.Dir(ep.Addr)); got[:3] != "hv-" {
		t.Fatalf("fallback dir = %q, want an hv-<uid> directory", got)
	}
	if DefaultTransport().Name() != "unix" {
		t.Fatalf("transport name = %q", DefaultTransport().Name())
	}
}
