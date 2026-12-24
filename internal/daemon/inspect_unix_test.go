//go:build !windows

package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/testsock"
)

func TestInspectEndpointPassesWhatListenMakes(t *testing.T) {
	ep := Endpoint{Addr: testsock.Path(t, "hv.sock")}
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	r := InspectEndpoint(ep)
	if !r.Exists || len(r.Problems) > 0 || r.Private == "" {
		t.Fatalf("a socket Listen made should inspect clean: %+v", r)
	}
}

func TestInspectEndpointReportsALooseDirectory(t *testing.T) {
	dir := testsock.Dir(t)
	ep := Endpoint{Addr: filepath.Join(dir, "hv.sock")}
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if fi, _ := os.Stat(dir); fi.Mode().Perm()&0o077 == 0 {
		t.Skip("this filesystem ignores directory modes")
	}
	r := InspectEndpoint(ep)
	if len(r.Problems) == 0 || !strings.Contains(strings.Join(r.Problems, "\n"), "directory") || r.Private != "" {
		t.Fatalf("a 0755 socket directory must be reported: %+v", r)
	}
}

func TestInspectEndpointReportsALooseSocket(t *testing.T) {
	ep := Endpoint{Addr: testsock.Path(t, "hv.sock")}
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(ep.Addr, 0o666); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(ep.Addr); fi.Mode().Perm()&0o077 == 0 {
		t.Skip("this filesystem ignores socket modes")
	}
	r := InspectEndpoint(ep)
	if len(r.Problems) == 0 || !strings.Contains(r.Problems[0], "0666") {
		t.Fatalf("a 0666 socket must be reported: %+v", r)
	}
}

func TestInspectEndpointNothingThere(t *testing.T) {
	ep := Endpoint{Addr: filepath.Join(testsock.Dir(t), "missing", "hv.sock")}
	r := InspectEndpoint(ep)
	if r.Exists || len(r.Problems) > 0 {
		t.Fatalf("a missing endpoint is neither a problem nor present: %+v", r)
	}
}

// A socket whose daemon died is present but answers nothing: that is how
// `hv doctor` tells a stale socket from a live one.
func TestInspectEndpointSeesAStaleSocket(t *testing.T) {
	ep := Endpoint{Addr: testsock.Path(t, "hv.sock")}
	ln, err := net.Listen("unix", ep.Addr)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = os.Chmod(ep.Addr, socketMode)
	_ = ln.Close()

	r := InspectEndpoint(ep)
	if !r.Exists {
		t.Fatalf("the corpse socket must be seen: %+v", r)
	}
	if _, err := DefaultTransport().Dial(context.Background(), ep); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("dial a stale socket: %v, want ErrNotRunning", err)
	}
	if _, err := os.Lstat(ep.Addr); err != nil {
		t.Fatalf("inspecting must not remove the socket: %v", err)
	}
}

// LookupEndpoint names the same socket DefaultEndpoint does, but must not
// make (or tighten) its directory: doctor would then inspect its own repair.
func TestLookupEndpointCreatesNothing(t *testing.T) {
	runtime := filepath.Join(testsock.Dir(t), "rt")
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv(InstanceEnv, "doctor-test")
	got, err := LookupEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runtime); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LookupEndpoint created %s: %v", runtime, err)
	}
	want, err := DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("LookupEndpoint = %s, DefaultEndpoint = %s", got, want)
	}
}

func TestInspectEndpointRefusesANonSocket(t *testing.T) {
	ep := Endpoint{Addr: testsock.Path(t, "hv.sock")}
	if err := os.WriteFile(ep.Addr, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := InspectEndpoint(ep)
	if !r.Exists || len(r.Problems) == 0 || !strings.Contains(r.Problems[0], "not a socket") {
		t.Fatalf("a regular file at the socket path must be reported: %+v", r)
	}
}
