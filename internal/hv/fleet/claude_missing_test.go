package fleet

import (
	"context"
	"testing"
)

// A machine with no Claude Code (a Codex- or Gemini-only user) must not see a
// discovery error on every poll.
func TestClaudeSourceIsQuietWithoutClaude(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	got, err := NewClaudeSource().Scan(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("Scan = %v, %v; want nothing and no error", got, err)
	}
	// A binary the user named explicitly and that is missing IS an error.
	if _, err := (&ClaudeSource{Bin: "/nonexistent/claude"}).Scan(context.Background()); err == nil {
		t.Fatal("a configured binary that is missing must be reported")
	}
}
