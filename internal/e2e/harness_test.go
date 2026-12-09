package e2e

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/testsock"
)

// ---------------------------------------------------------------------------
// Flavours: the same test body against the reference stack and the shipping one
// ---------------------------------------------------------------------------

// flavour is one implementation of the stack under the socket.
//
// Every test here runs once per flavour. "reference" is this package's own
// Manager and handlers and always runs; "wired" is the shipping implementation
// and SKIPS with a precise reason until a lane sets [ManagerFactory] and
// [HandlerRegistrar]. A skip is loud on purpose: a run where only "reference"
// ran has not proved anything about what hv ships.
type flavour struct {
	name  string
	skip  string
	build func(t *testing.T) (session.Manager, func(*daemon.Server, session.Manager) error)
}

func flavours() []flavour {
	out := []flavour{{
		name: "reference",
		build: func(t *testing.T) (session.Manager, func(*daemon.Server, session.Manager) error) {
			return newRefManager(t), registerRefHandlers
		},
	}}
	ok, why := Wired()
	f := flavour{name: "wired"}
	if !ok {
		f.skip = why
	} else {
		f.build = func(t *testing.T) (session.Manager, func(*daemon.Server, session.Manager) error) {
			m, err := ManagerFactory()
			if err != nil {
				t.Fatalf("e2e.ManagerFactory: %v", err)
			}
			// Kill, THEN close. Manager.Close must not kill panes — that is the
			// contract this package exists to prove — so a cleanup that only
			// closed would leave this test's pane running for the rest of the
			// run, orphaned from any Manager that could still reach it. In the
			// flagship test that pane is a REAL Claude Code.
			t.Cleanup(func() {
				if infos, err := m.List(context.Background()); err == nil {
					for _, info := range infos {
						_ = m.Kill(context.Background(), info.ID)
					}
				}
				_ = m.Close()
			})
			return m, HandlerRegistrar
		}
	}
	return append(out, f)
}

// eachFlavour runs body once per flavour as a subtest.
func eachFlavour(t *testing.T, body func(t *testing.T, f flavour)) {
	for _, f := range flavours() {
		t.Run(f.name, func(t *testing.T) {
			if f.skip != "" {
				t.Skip(f.skip)
			}
			body(t, f)
		})
	}
}

// ---------------------------------------------------------------------------
// A daemon on a real socket, in a real temp dir
// ---------------------------------------------------------------------------

type harness struct {
	t   *testing.T
	ep  daemon.Endpoint
	srv *daemon.Server
	m   session.Manager
}

// startDaemon brings up a real daemon on a private endpoint.
//
// The endpoint is inside t.TempDir() on Unix and a per-test named pipe on
// Windows, so two tests never share a control channel and nothing here can reach
// the developer's live daemon.
func startDaemon(t *testing.T, f flavour, tune ...func(*daemon.ServerOptions)) *harness {
	t.Helper()
	m, register := f.build(t)

	opts := daemon.ServerOptions{
		Endpoint: testEndpoint(t),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:  "e2e",
	}
	for _, fn := range tune {
		fn(&opts)
	}
	srv := daemon.NewServer(opts)
	if err := register(srv, m); err != nil {
		t.Fatalf("registering handlers: %v", err)
	}
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen on %s: %v", opts.Endpoint, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Error("daemon Serve did not return after Shutdown")
		}
	})
	return &harness{t: t, ep: opts.Endpoint, srv: srv, m: m}
}

func testEndpoint(t *testing.T) daemon.Endpoint {
	t.Helper()
	if runtime.GOOS == "windows" {
		return daemon.Endpoint{Addr: fmt.Sprintf(`\\.\pipe\hv-e2e-%d-%s`, os.Getpid(), sanitizeName(t.Name()))}
	}
	// A unix socket path is capped near 104 bytes, and t.TempDir() embeds
	// t.Name() (under macOS's already long $TMPDIR), so the directory comes
	// from testsock and the file name is fixed.
	return daemon.Endpoint{Addr: testsock.Path(t, "hv.sock")}
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// dial connects a client and reports the viewport it is attaching at. The client
// is closed by cleanup unless a test drops it deliberately.
func (h *harness) dial(name string) *daemon.Client {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := daemon.Dial(ctx, daemon.ClientOptions{
		Endpoint:    h.ep,
		Name:        name,
		Version:     "e2e",
		EventBuffer: 4096,
	})
	if err != nil {
		h.t.Fatalf("dial %s: %v", name, err)
	}
	h.t.Cleanup(func() { _ = c.Close() })
	return c
}

func ctxOf(t *testing.T, d time.Duration) (context.Context, func()) {
	t.Helper()
	return context.WithTimeout(context.Background(), d)
}

// ---------------------------------------------------------------------------
// What a CLIENT can see: the grid, decoded from a snapshot off the wire
// ---------------------------------------------------------------------------

func decodeVersion(b []byte) uint16 {
	if len(b) < 10 {
		return 0
	}
	return binary.LittleEndian.Uint16(b[6:8])
}

// clientGrid fetches a pane snapshot over the socket and renders it the way a
// client's own renderer would.
//
// This is deliberately the client's view and not the Manager's: the point of
// these tests is that the agent's TUI survives the trip through
// pane.EncodeSnapshot, the frame codec and the socket, not that it exists in the
// daemon's memory.
func clientGrid(t *testing.T, c *daemon.Client, sid, pid string) (rows []string, snap *pane.Snapshot) {
	t.Helper()
	ctx, cancel := ctxOf(t, 15*time.Second)
	defer cancel()
	res, err := c.FetchSnapshot(ctx, daemon.SnapshotFetchRequest{
		SessionID: sid, PaneID: pid, ScrollbackLines: -1,
	})
	if err != nil {
		t.Fatalf("snapshot.fetch: %v", err)
	}
	snap, err = pane.DecodeSnapshot(res.Encoded)
	if err != nil {
		t.Fatalf("decoding the snapshot a client was served: %v", err)
	}
	return snapshotRows(snap), snap
}

// snapshotRows renders a snapshot's visible grid as one string per row, with the
// same cell rules a renderer must use: a zero-width empty cell is the
// continuation half of a wide cluster and paints nothing, an empty cell of
// width >= 1 is a space.
func snapshotRows(s *pane.Snapshot) []string {
	out := make([]string, 0, len(s.Grid))
	for _, row := range s.Grid {
		var b strings.Builder
		for _, c := range row.Cells(s.Cols) {
			switch {
			case c.Content == "" && c.Width == 0:
			case c.Content == "":
				b.WriteByte(' ')
			default:
				b.WriteString(c.Content)
			}
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	return out
}

func dumpGrid(rows []string) string {
	var b strings.Builder
	for i, r := range rows {
		fmt.Fprintf(&b, "\n%2d |%s|", i, r)
	}
	return b.String()
}

func rowIndexContaining(rows []string, sub string) int {
	for i, r := range rows {
		if strings.Contains(r, sub) {
			return i
		}
	}
	return -1
}

func anyRowContains(rows []string, sub string) bool { return rowIndexContaining(rows, sub) >= 0 }

// waitForGrid polls a client's view of a pane until want says it is ready.
func waitForGrid(t *testing.T, c *daemon.Client, sid, pid string, within time.Duration, what string,
	want func(rows []string, snap *pane.Snapshot) bool) ([]string, *pane.Snapshot) {
	t.Helper()
	// NOT `deadline := time.Now().After`: a bound method value freezes its
	// receiver, so that comparison is "was the clock at the top of this function
	// after the deadline", which is false for ever. It turned every failure of
	// every caller into an infinite loop that only the package-level test
	// timeout could end, with no message saying what was being waited for.
	end := time.Now().Add(within)
	for {
		rows, snap := clientGrid(t, c, sid, pid)
		if want(rows, snap) {
			return rows, snap
		}
		if time.Now().After(end) {
			t.Fatalf("waited %s for %s and it never happened; the grid a client was served was:%s",
				within, what, dumpGrid(rows))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// awaitEvent waits for one event kind on a client's stream.
func awaitEvent(t *testing.T, c *daemon.Client, kind daemon.EventKind, within time.Duration) json.RawMessage {
	t.Helper()
	end := time.After(within)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				t.Fatalf("the event stream closed while waiting for %s", kind)
			}
			if ev.Kind == kind {
				return ev.Payload
			}
		case <-end:
			t.Fatalf("no %s event within %s", kind, within)
		}
	}
}

// countEvents drains whatever has arrived so far.
func countEvents(c *daemon.Client, kind daemon.EventKind, within time.Duration) int {
	n := 0
	end := time.After(within)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				return n
			}
			if ev.Kind == kind {
				n++
			}
		case <-end:
			return n
		}
	}
}

// ---------------------------------------------------------------------------
// Test programs
// ---------------------------------------------------------------------------

// shellCommand returns a command that runs script in a POSIX shell, or skips.
//
// The cheap tests here need a long-lived program that prints what it is told.
// `sh` is that program everywhere hv is developed; on a machine without one the
// test says so rather than inventing a Windows equivalent it cannot verify.
func shellCommand(t *testing.T, script string) []string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("no POSIX sh on this machine (%v), so this test has no pane program to run", err)
	}
	return []string{sh, "-c", script}
}

// isolatedClaude returns the command and environment for a REAL Claude Code in
// total isolation, plus the directory it will run in.
//
// It is the same approach as pane.startIsolatedClaude (internal/pane's gate
// tests), reproduced here because that helper is a test-only symbol of another
// package: HOME and CLAUDE_CONFIG_DIR both inside t.TempDir(), seeded with just
// enough config to reach the prompt, so the agent can neither read nor write the
// developer's real ~/.claude, joins no session, needs no credentials, and is
// invisible to the live Claude Code sessions running on this machine.
func isolatedClaude(t *testing.T) (cmd []string, dir string, env []string) {
	t.Helper()
	if testing.Short() {
		t.Skip("this drives a real agent TUI; -short skips it")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("the claude binary is not on this machine, so the whole-stack paste gate cannot run here")
	}
	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	work := filepath.Join(home, "work")
	for _, d := range []string{cfg, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	seed := `{"hasCompletedOnboarding":true,"theme":"dark","projects":{"` + work +
		`":{"hasTrustDialogAccepted":true,"hasCompletedProjectOnboarding":true,"allowedTools":[],"history":[]}}}`
	if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{bin}, work, []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + cfg,
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	}
}

// agentTimeout bounds the real-agent interaction. Claude Code's startup is
// seconds; the tests poll rather than sleep, so this is a ceiling, not a cost.
const agentTimeout = 90 * time.Second

// promptMarker is Claude Code's input marker.
const promptMarker = "❯"

// isRule reports whether a row is one of the TUI's horizontal rules: a long run
// of one box-drawing character and nothing else.
func isRule(row string) bool {
	trimmed := strings.TrimSpace(row)
	if len([]rune(trimmed)) < 10 {
		return false
	}
	var first rune
	for i, r := range trimmed {
		if i == 0 {
			first = r
			if r < 0x2500 || r > 0x257f {
				return false
			}
			continue
		}
		if r != first {
			return false
		}
	}
	return true
}

// inputBoxHeight counts the rows between the rules that bracket the input box,
// or 0 when the box cannot be located — which a caller treats as "unknown", not
// as a failure, so a box-drawing change in a future Claude Code release cannot
// turn these tests red for the wrong reason.
func inputBoxHeight(rows []string) int {
	p := rowIndexContaining(rows, promptMarker)
	if p < 0 {
		return 0
	}
	top, bottom := -1, -1
	for i := p - 1; i >= 0; i-- {
		if isRule(rows[i]) {
			top = i
			break
		}
	}
	for i := p + 1; i < len(rows); i++ {
		if isRule(rows[i]) {
			bottom = i
			break
		}
	}
	if top < 0 || bottom < 0 {
		return 0
	}
	return bottom - top - 1
}
