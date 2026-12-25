package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// newRecordingServer is newRealManagerServer with recording configured.
func newRecordingServer(t *testing.T, o RecordOptions) *realFixture {
	t.Helper()
	f := newRealManagerServer(t, 0, 0, 0)
	// A second server over the same Mux, configured to record: the
	// fixture's own server is left as it is.
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{
		Transport: DefaultTransport(), Endpoint: ep, Logger: quietLogger(), Version: "test",
		HandshakeTimeout: 2 * time.Second, Manager: f.mux, Record: o,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		<-done
	})
	f.srv, f.ep = srv, ep
	return f
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRecordVerbs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "recordings")
	f := newRecordingServer(t, RecordOptions{Dir: dir, Term: "xterm-256color"})
	ctx := context.Background()
	c := dialTest(t, f.ep)
	if !c.Hello().Has(FeatureRecord) {
		t.Fatal("a daemon with panes does not advertise recording")
	}
	si, err := c.CreateSession(ctx, SessionCreateRequest{Name: "api", Command: []string{"claude"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := c.ListRecordings(ctx); len(got.Recordings) != 0 || got.Dir != dir {
		t.Fatalf("before any start: %+v; nothing is recorded unless asked", got)
	}

	rec, err := c.StartRecording(ctx, RecordStartRequest{SessionID: si.ID})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(rec.Path) != dir || !strings.HasPrefix(filepath.Base(rec.Path), "api-"+si.ID+"-") ||
		!rec.Active || rec.PaneID != si.Panes[0].ID {
		t.Fatalf("started %+v", rec)
	}
	if runtime.GOOS != "windows" {
		for p, want := range map[string]os.FileMode{dir: 0o700, rec.Path: 0o600} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
				t.Fatalf("%s: mode %v, want %v (err %v)", p, fi.Mode().Perm(), want, err)
			}
		}
	}
	if _, err := c.StartRecording(ctx, RecordStartRequest{SessionID: si.ID}); err == nil {
		t.Fatal("a second recording of the same pane was started")
	}
	if _, err := c.StartRecording(ctx, RecordStartRequest{SessionID: si.ID, Path: "relative.cast"}); err == nil {
		t.Fatal("a relative path was accepted")
	}
	var pe *Error
	if _, err := c.StartRecording(ctx, RecordStartRequest{SessionID: "nope"}); !errors.As(err, &pe) || pe.Code != CodeNotFound {
		t.Fatalf("recording a missing session returned %v, want not_found", err)
	}

	f.runners()[0].emit("hello from the agent")
	waitFor(t, "the output to reach the file", func() bool {
		return strings.Contains(readFile(t, rec.Path), "hello from the agent")
	})
	if got, _ := c.ListRecordings(ctx); len(got.Recordings) != 1 || got.Recordings[0].Path != rec.Path {
		t.Fatalf("list = %+v", got)
	}

	stopped, err := c.StopRecording(ctx, RecordStopRequest{SessionID: si.ID})
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Active || stopped.Reason != "stopped" || stopped.Bytes == 0 {
		t.Fatalf("stopped %+v", stopped)
	}
	body := readFile(t, rec.Path)
	if !strings.HasPrefix(body, `{"version":2,"width":80,"height":24,`) || !strings.Contains(body, `"env":{"TERM":"xterm-256color"}`) {
		t.Fatalf("header: %s", strings.SplitN(body, "\n", 2)[0])
	}
	if !strings.Contains(body, `"m", "hv: recording ended: stopped"`) {
		t.Fatalf("no closing marker in:\n%s", body)
	}
	waitFor(t, "the list to empty", func() bool {
		got, _ := c.ListRecordings(ctx)
		return len(got.Recordings) == 0
	})
	if _, err := c.StopRecording(ctx, RecordStopRequest{SessionID: si.ID}); !errors.As(err, &pe) || pe.Code != CodeNotFound {
		t.Fatalf("stopping twice returned %v, want not_found", err)
	}
	if _, err := c.StartRecording(ctx, RecordStartRequest{SessionID: si.ID, Path: rec.Path}); err == nil ||
		!strings.Contains(err.Error(), "will not overwrite") {
		t.Fatalf("recording over an existing file returned %v", err)
	}
	if n := f.totalCloses(); n != 0 {
		t.Fatalf("recording ended %d pane(s)", n)
	}
}

// TestRecordAll: with Record.All every new pane is recorded, and a daemon
// that stops closes the files with a marker saying so.
func TestRecordAll(t *testing.T) {
	dir := t.TempDir()
	f := newRecordingServer(t, RecordOptions{Dir: dir, All: true})
	ctx := context.Background()
	c := dialTest(t, f.ep)
	si, err := c.CreateSession(ctx, SessionCreateRequest{Name: "w", Command: []string{"claude"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreatePane(ctx, PaneCreateRequest{SessionID: si.ID, Command: []string{"sh"}, Direction: SplitVertical}); err != nil {
		t.Fatal(err)
	}
	got, err := c.ListRecordings(ctx)
	if err != nil || len(got.Recordings) != 2 {
		t.Fatalf("list = %+v, %v; want both panes recorded", got, err)
	}
	f.srv.stopAllRecordings("the hv daemon stopped")
	for _, r := range got.Recordings {
		if body := readFile(t, r.Path); !strings.Contains(body, "hv: recording ended: the hv daemon stopped") {
			t.Fatalf("%s has no closing marker:\n%s", r.Path, body)
		}
	}
}
