package fleet

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Screens captured from the real CLIs under hv (`hv peek`, plain; the .ansi
// file next to each is the `hv peek -ansi` capture of the same screen). Each
// file's header names the harness, the reading it must get, and the CLI
// version it was measured on. They are the first screen a freshly installed
// agent shows with no account, which is where an agent hv cannot read sits
// "unknown" while it is really waiting on the person. The claude-code-2.1.325
// ones are later screens, captured with tmux, for issue #33 (mention_menu.go).
func TestRealFirstScreensAreRead(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "screens", "*.txt"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".txt")
		t.Run(name, func(t *testing.T) {
			harnessID, want, screen := readScreenFixture(t, f)
			if _, err := os.Stat(strings.TrimSuffix(f, ".txt") + ".ansi"); err != nil {
				t.Errorf("no -ansi capture next to %s: %v", name, err)
			}
			src := testHarnessSource(t, nil, func(context.Context, Session) ([]string, bool) { return screen, true })
			sess := src.SessionAs(context.Background(), harnessID, "test", Proc{PID: 1})
			if sess.State != want {
				t.Fatalf("%s reads as %s (%s), want %s", name, sess.State, sess.StateReason, want)
			}
		})
	}
}

// The supplement only adds readings: a screen the bundled rules already read
// keeps the bundled reading and its words.
func TestSupplementNeverOverridesTheBundledRules(t *testing.T) {
	sup, ids := Supplement()
	if sup == nil || len(ids) == 0 {
		t.Fatal("the supplementary manifests did not load")
	}
	for _, id := range []string{"gemini-cli", "qwen", "aider"} {
		if !ids[id] {
			t.Errorf("no supplement for %s", id)
		}
	}
	working := []string{"⠏ Thinking about it (esc to cancel, 3s)"}
	src := testHarnessSource(t, nil, func(context.Context, Session) ([]string, bool) { return working, true })
	sess := src.SessionAs(context.Background(), "gemini-cli", "test", Proc{PID: 1})
	if sess.State != StateWorking || strings.HasPrefix(sess.StateReason, "hv supplement") {
		t.Fatalf("got %s (%s), want the bundled working reading", sess.State, sess.StateReason)
	}
}

func TestSupplementLoadsCleanly(t *testing.T) {
	if _, _, errs := loadSupplement(); len(errs) > 0 {
		t.Fatalf("supplementary manifests: %v", errs)
	}
}

// readScreenFixture reads a "# harness: / # want:" header, a --- line, and the
// screen.
func readScreenFixture(t *testing.T, path string) (string, State, []string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, body, ok := strings.Cut(string(data), "\n---\n")
	if !ok {
		t.Fatalf("%s: no --- line between header and screen", path)
	}
	var id, want string
	for _, line := range strings.Split(head, "\n") {
		if v, ok := strings.CutPrefix(line, "# harness: "); ok {
			id = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "# want: "); ok {
			want = strings.TrimSpace(v)
		}
	}
	if id == "" || want == "" {
		t.Fatalf("%s: header needs # harness: and # want:", path)
	}
	return id, State(want), strings.Split(strings.TrimRight(body, "\n"), "\n")
}
