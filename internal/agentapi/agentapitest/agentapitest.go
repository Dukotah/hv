// Package agentapitest is the shared test rig for the agent API and the MCP
// server: a real daemon on a private endpoint, and a tiny fake coding agent with
// a harness manifest that reads its screen. It is imported only by tests.
//
// SAFETY: the daemon listens inside t.TempDir() (a per-test named pipe on
// Windows), so nothing here can reach the developer's live daemon or agents,
// and the manifest is written into a temp dir, never into a real config.
package agentapitest

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
	"tuios.dev/harness"
)

// Daemon is a running test daemon.
type Daemon struct {
	Endpoint daemon.Endpoint
	Manager  session.Manager
}

// StartDaemon brings up a real daemon — the shipping session.Manager and
// handlers — on a private endpoint, torn down (panes killed) at cleanup.
func StartDaemon(t testing.TB) *Daemon {
	t.Helper()
	ep := endpoint(t)
	mgr := session.New()
	srv := daemon.NewServer(daemon.ServerOptions{
		Endpoint: ep,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:  "agentapitest",
		Manager:  mgr,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen on %s: %v", ep.Addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		if infos, err := mgr.List(context.Background()); err == nil {
			for _, in := range infos {
				_ = mgr.Kill(context.Background(), in.ID)
			}
		}
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		select {
		case err := <-served:
			if err != nil {
				t.Logf("daemon Serve returned: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon Serve did not return after Shutdown")
		}
		_ = mgr.Close()
	})
	return &Daemon{Endpoint: ep, Manager: mgr}
}

// Dial connects a client to the test daemon, closed at cleanup.
func (d *Daemon) Dial(t testing.TB) *daemon.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := daemon.Dial(ctx, daemon.ClientOptions{Endpoint: d.Endpoint, Name: "agentapitest"})
	if err != nil {
		t.Fatalf("dial test daemon: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func endpoint(t testing.TB) daemon.Endpoint {
	if runtime.GOOS == "windows" {
		var b strings.Builder
		for _, r := range t.Name() {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			} else {
				b.WriteByte('-')
			}
		}
		return daemon.Endpoint{Addr: fmt.Sprintf(`\\.\pipe\hv-agentapi-%d-%d-%s`, os.Getpid(), time.Now().UnixNano(), b.String())}
	}
	// A unix socket path is capped near 104 bytes: a fixed name in a short
	// temp dir rather than t.TempDir(), whose path embeds the test name.
	dir, err := os.MkdirTemp("", "hvaa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return daemon.Endpoint{Addr: filepath.Join(dir, "hv.sock")}
}

// FakeAgentManifest identifies the fake agent (see fakeagent.go) by its name
// and reads its three screens. comm as well as argv0, as every shipped
// manifest has: argv0 matching keeps a Windows ".exe", the process name does
// not.
const FakeAgentManifest = `schema_version = 1
id             = "fakeagent"
display_name   = "Fake agent"
priority       = 10

[detect]
comm  = ["fakeagent"]
argv0 = ["fakeagent"]

[screen]
enabled   = true
fold_case = true
lines     = 30

[[screen.rule]]
state    = "needs_input"
priority = 30
kind     = "approval"
message  = "Asks whether to proceed."
all      = ["do you want to proceed?"]

[[screen.rule]]
state    = "working"
priority = 20
message  = "Works on a task."
all      = ["esc to interrupt"]

[[screen.rule]]
state    = "idle"
priority = 5
message  = "Waits at its prompt."
regex    = ['(?im)^ready>']
`

// FakeAgent writes the fake agent and its manifest into temp dirs and returns
// the command that runs it, a directory to run it in, the manifest directory,
// and a registry that includes the manifest. The calling package's TestMain
// must be [Main]. It runs on every OS the tests do.
func FakeAgent(t testing.TB) (cmd []string, workDir, manifestDir string, reg *harness.Registry) {
	t.Helper()
	agent := copyTestBinary(t, t.TempDir(), fakeAgentName)
	manifestDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(manifestDir, "fakeagent.toml"), []byte(FakeAgentManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, errs := harness.Load(manifestDir)
	for _, e := range errs {
		t.Fatalf("fake agent manifest did not load: %v", e)
	}
	if reg.Lookup("fakeagent") == nil {
		t.Fatal("fake agent manifest loaded but is not in the registry")
	}
	return []string{agent}, t.TempDir(), manifestDir, reg
}
