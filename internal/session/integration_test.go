package session

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestRealPaneEndToEnd runs the Manager against a real PTY and a real child, so
// the fake-runner suite above is not the only evidence that the wiring works:
// output reaches a subscriber, the geometry drives the PTY (the child reports
// the size it was given), and the exit is published with the child's status.
func TestRealPaneEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the shell script this test runs is POSIX")
	}
	m := New()
	t.Cleanup(func() { _ = m.Close() })
	ctx := context.Background()

	s, err := m.Create(ctx, CreateSpec{Name: "real", Cols: 90, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	// stty reports the size of the PTY hv opened, which is the rectangle layout
	// assigned the pane.
	pi, err := m.NewPane(ctx, s.ID, PaneSpec{
		Command: []string{"/bin/sh", "-c", "stty size; exit 3"},
	})
	if err != nil {
		t.Fatalf("new pane: %v", err)
	}
	if pi.Pid == 0 {
		t.Fatal("pane has no pid")
	}
	if pi.Cols != 90 || pi.Rows != 30 {
		t.Fatalf("pane = %dx%d, want the whole 90x30 viewport", pi.Cols, pi.Rows)
	}

	var sb strings.Builder
	var exitErr string
	deadline := time.After(20 * time.Second)
	for {
		done := false
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("stream ended early; output so far %q", sb.String())
			}
			switch ev.Kind {
			case EventPaneOutput:
				sb.Write(ev.Data)
			case EventPaneExit:
				exitErr = ev.ExitErr
				done = true
			}
		case <-deadline:
			t.Fatalf("no exit event; output so far %q", sb.String())
		}
		if done {
			break
		}
	}
	if !strings.Contains(sb.String(), "30 90") {
		t.Fatalf("child reported a different size than its rectangle: %q", sb.String())
	}
	if !strings.Contains(exitErr, "3") {
		t.Fatalf("exit error = %q, want the exit status 3 in it", exitErr)
	}

	// The grid of the dead pane is still there.
	if _, err := m.Snapshot(ctx, s.ID, pi.ID, 0); err != nil {
		t.Fatalf("snapshot of the exited pane: %v", err)
	}
	if err := m.Kill(ctx, s.ID); err != nil {
		t.Fatalf("kill: %v", err)
	}
}

// TestRealPaneGeometryResizesThePTY starts a shell that prints its size on every
// SIGWINCH, so the resize path is checked against a real TIOCSWINSZ rather than
// against bookkeeping.
func TestRealPaneGeometryResizesThePTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the shell script this test runs is POSIX")
	}
	m := New()
	t.Cleanup(func() { _ = m.Close() })
	ctx := context.Background()

	// The shell says when its trap is installed, and the split waits for that.
	// Without the wait the resize raced the shell's startup: a SIGWINCH that
	// lands before `trap` runs is simply lost, the child never prints, and the
	// test fails with no output at all. A fast Linux box always won the race;
	// a macOS CI runner did not.
	ready := filepath.Join(t.TempDir(), "trapped")
	s, err := m.Create(ctx, CreateSpec{Cols: 100, Rows: 40, First: &PaneSpec{
		Command: []string{"/bin/sh", "-c", `trap 'stty size' WINCH; : > "$1"; while :; do sleep 0.05; done`, "sh", ready},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the shell never installed its WINCH trap")
		}
	}
	p := s.Panes[0].ID
	ch, cancel, err := m.Subscribe(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	// Splitting halves the first pane, which must reach the child as a resize.
	if _, err := m.NewPane(ctx, s.ID, PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 30"}}); err != nil {
		t.Fatal(err)
	}
	info, err := m.Get(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	var want string
	for _, pi := range info.Panes {
		if pi.ID == p {
			want = formatSize(pi.Rows, pi.Cols)
		}
	}
	if want == "" {
		t.Fatal("first pane vanished")
	}

	var sb strings.Builder
	deadline := time.After(20 * time.Second)
	for !strings.Contains(sb.String(), want) {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("stream ended; output %q, want %q", sb.String(), want)
			}
			if ev.Kind == EventPaneOutput && ev.Pane == p {
				sb.Write(ev.Data)
			}
		case <-deadline:
			t.Fatalf("child never reported %q; output %q", want, sb.String())
		}
	}
	if err := m.Kill(ctx, s.ID); err != nil {
		t.Fatalf("kill: %v", err)
	}
}

func formatSize(rows, cols int) string {
	return itoa(rows) + " " + itoa(cols)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
