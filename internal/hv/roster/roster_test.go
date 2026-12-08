package roster

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Dukotah/hv/internal/hv/agents"
	"github.com/Dukotah/hv/internal/hv/session"
)

func TestALiveRosterBecomesLostWhenADaemonStarts(t *testing.T) {
	t.Setenv(DirEnv, t.TempDir())
	want := []Entry{{Name: "api", Dir: "/src/api", Command: []string{"claude"}}}
	if err := Save(want); err != nil {
		t.Fatal(err)
	}
	if got := Lost(); len(got) != 0 {
		t.Fatalf("lost before a restart: %v", got)
	}
	n, err := Rotate()
	if err != nil || n != 1 {
		t.Fatalf("Rotate = %d, %v", n, err)
	}
	if got := Lost(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Lost = %v, want %v", got, want)
	}
	// A second start with nothing running must keep the offer.
	if n, err := Rotate(); err != nil || n != 0 {
		t.Fatalf("second Rotate = %d, %v", n, err)
	}
	if got := Lost(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Lost after an empty restart = %v, want %v", got, want)
	}
	if err := Forget(); err != nil {
		t.Fatal(err)
	}
	if got := Lost(); len(got) != 0 {
		t.Fatalf("Lost after Forget = %v", got)
	}
	if err := Forget(); err != nil {
		t.Fatalf("Forget twice: %v", err)
	}
}

func TestAnExitedAgentIsNotInTheRoster(t *testing.T) {
	got := FromSessions([]session.Info{
		{ID: "s1", Name: "live", Panes: []session.PaneInfo{{ID: "p1", Command: []string{"claude"}, Dir: "/a"}}},
		{ID: "s2", Name: "dead", Panes: []session.PaneInfo{{ID: "p1", Command: []string{"claude"}, Dir: "/b", Exited: true}}},
		{ID: "s3", Panes: []session.PaneInfo{
			{ID: "p1", Command: []string{"claude"}, Dir: "/c", Exited: true},
			{ID: "p2", Command: []string{"claude", "--x"}, Dir: "/c2"},
		}},
	})
	want := []Entry{
		{Name: "live", Dir: "/a", Command: []string{"claude"}},
		{Name: "s3", Dir: "/c2", Command: []string{"claude", "--x"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FromSessions = %v, want %v", got, want)
	}
}

func TestResumeOnlyContinuesAConversationThatExists(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	dir := filepath.Join("C:", "Users", "me", "my.app")
	if got := ResumeCommand(Entry{Dir: dir, Command: []string{"claude"}}); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Fatalf("with no conversation: %v", got)
	}
	enc := agents.ClaudeProjectKey(dir)
	if err := os.MkdirAll(filepath.Join(cfg, "projects", enc), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "projects", enc, "abc.jsonl"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in, want []string
	}{
		{[]string{"claude"}, []string{"claude", "--continue"}},
		{[]string{`C:\bin\Claude.exe`, "--dangerously-skip-permissions"}, []string{`C:\bin\Claude.exe`, "--dangerously-skip-permissions", "--continue"}},
		{[]string{"claude", "--resume", "x"}, []string{"claude", "--resume", "x"}},
		{[]string{"claude", "-c"}, []string{"claude", "-c"}},
		{[]string{"cmd.exe"}, []string{"cmd.exe"}},
	}
	for _, c := range cases {
		if got := ResumeCommand(Entry{Dir: dir, Command: c.in}); !reflect.DeepEqual(got, c.want) {
			t.Errorf("ResumeCommand(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}
