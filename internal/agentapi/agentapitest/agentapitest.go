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

// FakeAgentScript is a POSIX-sh "coding agent". It clears its screen on every
// state change, so exactly one state's words are ever on it:
//
//	READY>                      idle, waiting for a task
//	working on: X  (esc to interrupt)   working, for one second
//	done: X  READY>             idle again
//	"ask"  -> Do you want to proceed? 1. Yes 2. No   needs_input until a line
//	"exit" -> exits with status 7
const FakeAgentScript = `#!/bin/sh
cls() { printf '\033[2J\033[H'; }
cls; echo "fake agent"; printf 'READY> '
while IFS= read -r line; do
  case "$line" in
    ask)
      cls; echo "Do you want to proceed?"; echo " 1. Yes"; echo " 2. No"; printf 'choice: '
      IFS= read -r ans
      cls; echo "answered: $ans"; printf 'READY> ' ;;
    exit)
      cls; echo "bye"; exit 7 ;;
    *)
      cls; echo "working on: $line"; echo "(esc to interrupt)"
      sleep 1
      cls; echo "done: $line"; printf 'READY> ' ;;
  esac
done
`

// FakeAgentManifest identifies the fake agent by the name of its script and
// reads its three screens.
const FakeAgentManifest = `schema_version = 1
id             = "fakeagent"
display_name   = "Fake agent"
priority       = 10

[detect]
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
// and a registry that includes the manifest. It skips where there is no POSIX
// shell to run the script: on Windows a pane is a ConPTY and the script is not
// a program it can start.
func FakeAgent(t testing.TB) (cmd []string, workDir, manifestDir string, reg *harness.Registry) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent is a POSIX shell script; this end-to-end test runs on Unix only")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh to run the fake agent")
	}
	bin := t.TempDir()
	script := filepath.Join(bin, "fakeagent")
	if err := os.WriteFile(script, []byte(FakeAgentScript), 0o755); err != nil {
		t.Fatal(err)
	}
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
	return []string{script}, t.TempDir(), manifestDir, reg
}
