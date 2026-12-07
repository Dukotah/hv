package remote

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/session"
)

// TestTypingIntoAMirroredPaneReachesTheProgram is the regression test for the
// bug that made every daemon-owned pane read-only: the Console sends keys to the
// backend Manager.Backend returns, that backend was the local mirror, and the
// mirror discards its input. So this test does exactly what the Console does —
// SendKey and Paste on the Backend — and asserts on what the REAL program in the
// REAL PTY received, by having it write that to a file.
func TestTypingIntoAMirroredPaneReachesTheProgram(t *testing.T) {
	rig := newLiveRig(t)
	ctx := context.Background()
	dir := t.TempDir()

	info, err := rig.m.Create(ctx, session.CreateSpec{
		Name: "typing", Cols: 60, Rows: 10,
		First: &session.PaneSpec{Dir: dir, Command: []string{"/bin/sh", "-c",
			`read a; printf "%s" "$a" > typed; read b; printf "%s" "$b" > pasted; sleep 30`}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pid := info.Panes[0].ID
	_, stop, err := rig.m.Subscribe(ctx, info.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer stop()

	be, ok := rig.m.Backend(info.ID, pid)
	if !ok {
		t.Fatal("no backend for the pane")
	}
	enter := pane.KeyEvent{Code: "enter", Press: true}

	for _, r := range "hello" {
		if err := be.SendKey(pane.KeyEvent{Text: string(r), Press: true}); err != nil {
			t.Fatalf("SendKey(%q): %v", r, err)
		}
	}
	if err := be.SendKey(enter); err != nil {
		t.Fatalf("SendKey(enter): %v", err)
	}
	wantFile(t, filepath.Join(dir, "typed"), "hello")

	if err := be.Paste([]byte("from-the-clipboard")); err != nil {
		t.Fatalf("Paste: %v", err)
	}
	if err := be.SendKey(enter); err != nil {
		t.Fatalf("SendKey(enter): %v", err)
	}
	wantFile(t, filepath.Join(dir, "pasted"), "from-the-clipboard")
}

func wantFile(t *testing.T, path, want string) {
	t.Helper()
	eventually(t, path+" to contain "+want, 10*time.Second, func() bool {
		got, _ := os.ReadFile(path)
		return string(got) == want
	})
}
