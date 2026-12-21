package roster

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/fleet"
)

func TestRestoreWithoutClaudeListing(t *testing.T) {
	dir := t.TempDir()
	claudeConversations(t, dir, idA)
	batch := RestoreBatch{source: &fleet.ClaudeSource{Run: func(ctx context.Context) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded background lookup")
		}
		return nil, context.DeadlineExceeded
	}}}
	starter := &fakeStarter{}
	e := Entry{Name: "api", Dir: dir, Command: []string{"claude"}}
	_, notice, err := batch.Bring(t.Context(), e, starter)
	if err != nil || notice != "" || len(starter.started) != 1 {
		t.Fatalf("notice=%q err=%v started=%v", notice, err, starter.started)
	}
}

func TestRestoreRechecksLatestAfterListing(t *testing.T) {
	for _, tc := range []struct {
		name, background, notice string
		starts                   int
	}{
		{"new latest is running", idA, "api is running in the background (claude attach job42)", 0},
		{"old latest is running", idB, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			claudeConversations(t, dir, idA, idB)
			file := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", agents.ClaudeProjectKey(dir), idA+".jsonl")
			past := time.Now().Add(-time.Hour)
			if err := os.Chtimes(file, past, past); err != nil {
				t.Fatal(err)
			}
			batch := RestoreBatch{source: &fleet.ClaudeSource{Run: func(context.Context) ([]byte, error) {
				future := time.Now().Add(time.Hour)
				if err := os.Chtimes(file, future, future); err != nil {
					t.Fatal(err)
				}
				return []byte(`[{"kind":"background","id":"job42","sessionId":"` + tc.background + `","status":"busy"}]`), nil
			}}}
			starter := &fakeStarter{}
			e := Entry{Name: "api", Dir: dir, Command: []string{"claude"}}
			_, notice, err := batch.Bring(t.Context(), e, starter)
			if err != nil || notice != tc.notice || len(starter.started) != tc.starts {
				t.Fatalf("notice=%q err=%v started=%v", notice, err, starter.started)
			}
		})
	}
}

func TestRestoreBackground(t *testing.T) {
	dir := t.TempDir()
	claudeConversations(t, dir, idA, idB)
	old := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", agents.ClaudeProjectKey(dir), idA+".jsonl")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	scans := 0
	batch := RestoreBatch{source: &fleet.ClaudeSource{Run: func(context.Context) ([]byte, error) {
		scans++
		return []byte(`[{"kind":"background","id":"job42","sessionId":"` + idB + `","status":"busy"},
   {"kind":"background","id":"old","sessionId":"` + idA + `","state":"done"},
   {"kind":"interactive","pid":42,"sessionId":"` + idA + `","status":"idle"}]`), nil
	}}}
	for _, tc := range []struct {
		name, id string
		command  []string
		skip     bool
	}{
		{"unrelated", "", []string{"bash"}, false},
		{"foreground and finished only", idA, []string{"claude"}, false},
		{"saved id", idB, []string{"claude"}, true},
		{"latest", "", []string{"claude"}, true},
		{"previous continue", "", []string{"claude", "--continue"}, true},
		{"explicit older", "", []string{"claude", "--resume", idA}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			starter := &fakeStarter{}
			e := Entry{Name: "api", Dir: dir, SessionID: tc.id, Command: tc.command}
			_, notice, err := batch.Bring(t.Context(), e, starter)
			if err != nil {
				t.Fatal(err)
			}
			if tc.skip {
				if notice != "api is running in the background (claude attach job42)" || len(starter.started) != 0 {
					t.Fatalf("notice=%q started=%v", notice, starter.started)
				}
			} else if notice != "" || len(starter.started) != 1 {
				t.Fatalf("notice=%q started=%v", notice, starter.started)
			}
		})
	}
	if scans != 1 {
		t.Fatalf("got %d scans, want one", scans)
	}
}
