package roster

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeStarter struct {
	started   [][]string
	exitFirst bool
	discarded int
}

func (f *fakeStarter) Start(_ context.Context, cmd []string) error {
	f.started = append(f.started, cmd)
	return nil
}

func (f *fakeStarter) Exited(context.Context) (bool, error) {
	return f.exitFirst && len(f.started) == 1, nil
}

func (f *fakeStarter) Discard(context.Context) error {
	f.discarded++
	return nil
}

func TestBringRelaunchesEveryAgentWithItsOwnResume(t *testing.T) {
	prev := FallbackGrace
	FallbackGrace = 50 * time.Millisecond
	t.Cleanup(func() { FallbackGrace = prev })
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	dir := filepath.Join(home, "proj")

	for _, c := range []struct {
		name      string
		cmd       []string
		exitFirst bool
		want      [][]string
	}{
		// Claude with nothing on disk: plain, no watching needed.
		{"claude fresh", []string{"claude", "--dangerously-skip-permissions"}, false, [][]string{{"claude", "--dangerously-skip-permissions"}}},
		// Codex with no rollout for the folder: plain.
		{"codex fresh", []string{"codex"}, false, [][]string{{"codex"}}},
		// Gemini's history cannot be checked: continue, and it lived.
		{"gemini continued", []string{"gemini"}, false, [][]string{{"gemini", "--resume", "latest"}}},
		// ...and it died at once: replaced by a plain start.
		{"gemini fell back", []string{"gemini"}, true, [][]string{{"gemini", "--resume", "latest"}, {"gemini"}}},
		{"a shell", []string{"bash"}, true, [][]string{{"bash"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeStarter{exitFirst: c.exitFirst}
			got, err := Bring(context.Background(), Entry{Name: "x", Dir: dir, Command: c.cmd}, f)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(f.started, c.want) {
				t.Fatalf("started %v, want %v", f.started, c.want)
			}
			if !reflect.DeepEqual(got, c.want[len(c.want)-1]) {
				t.Fatalf("Bring returned %v, want the last start %v", got, c.want[len(c.want)-1])
			}
			if wantDiscard := len(c.want) - 1; f.discarded != wantDiscard {
				t.Fatalf("discarded %d, want %d", f.discarded, wantDiscard)
			}
			for _, cmd := range f.started {
				if cmd[0] != "claude" && strings.Contains(strings.Join(cmd, " "), "--continue") {
					t.Fatalf("Claude's continue flag reached %v", cmd)
				}
			}
		})
	}
}
