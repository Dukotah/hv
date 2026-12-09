package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const claudeSkip = "--dangerously-skip-permissions"

func TestAgentCommand(t *testing.T) {
	for _, c := range []struct {
		name  string
		cfg   Config
		agent string
		want  []string
	}{
		// The live config of hv's first user: the default agent with the
		// switch on. It must keep doing exactly what it did.
		{"legacy default", Config{SkipPermissions: true}, "", []string{"claude", claudeSkip}},
		{"legacy default, switch off", Config{}, "", []string{"claude"}},
		{"legacy command", Config{Command: []string{"claude", "--model", "opus"}, SkipPermissions: true}, "", []string{"claude", "--model", "opus", claudeSkip}},
		// Claude's flag must never reach another CLI.
		{"legacy command is codex", Config{Command: []string{"codex"}, SkipPermissions: true}, "", []string{"codex", "--dangerously-bypass-approvals-and-sandbox"}},
		{"legacy command unknown", Config{Command: []string{"my-agent"}, SkipPermissions: true}, "", []string{"my-agent"}},
		{"agent key", Config{Agent: "gemini", SkipPermissions: true}, "", []string{"gemini", "--approval-mode=yolo"}},
		{"agent wins over command", Config{Agent: "codex", Command: []string{"claude"}}, "", []string{"codex"}},
		{"agent with no skip flag", Config{Agent: "goose", SkipPermissions: true}, "", []string{"goose", "session"}},
		{"goose runs its session", Config{Agent: "goose"}, "", []string{"goose", "session"}},
		{"named built-in", Config{SkipPermissions: true}, "codex", []string{"codex", "--dangerously-bypass-approvals-and-sandbox"}},
		{"named by harness id", Config{}, "cursor-agent", []string{"cursor-agent"}},
		{"user agent", Config{Agents: map[string]AgentConfig{"review": {Command: []string{"claude", "--permission-mode", "plan"}}}}, "review", []string{"claude", "--permission-mode", "plan"}},
		{"user agent gets its program's flag", Config{SkipPermissions: true, Agents: map[string]AgentConfig{"fast": {Command: []string{"codex", "-m", "o4-mini"}}}}, "fast", []string{"codex", "-m", "o4-mini", "--dangerously-bypass-approvals-and-sandbox"}},
		{"user agent overrides a built-in", Config{Agents: map[string]AgentConfig{"codex": {Command: []string{"codex", "--search"}}}}, "codex", []string{"codex", "--search"}},
		{"user agent's own skip args", Config{SkipPermissions: true, Agents: map[string]AgentConfig{"mine": {Command: []string{"my-agent"}, SkipPermissionsArgs: []string{"--auto"}}}}, "mine", []string{"my-agent", "--auto"}},
		{"default is a user agent", Config{Agent: "Review", Agents: map[string]AgentConfig{"review": {Command: []string{"aider"}}}}, "", []string{"aider"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.cfg.AgentCommand(c.agent)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("AgentCommand(%q) = %v, want %v", c.agent, got, c.want)
			}
			if c.agent == "" && !reflect.DeepEqual(c.cfg.PaneCommand(), c.want) {
				t.Fatalf("PaneCommand = %v, want %v", c.cfg.PaneCommand(), c.want)
			}
			if !strings.Contains(got[0], "claude") && slices.Contains(got, claudeSkip) {
				t.Fatalf("Claude's flag handed to %v", got)
			}
		})
	}
}

func TestUnknownAgentIsReportedAndPaneCommandStillWorks(t *testing.T) {
	cfg := Config{Agent: "nope", Command: []string{"claude"}}
	if _, err := cfg.AgentCommand(""); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("AgentCommand: err = %v", err)
	}
	if _, err := cfg.AgentCommand("also-nope"); err == nil {
		t.Fatal("an unknown -agent must be an error, not a shell")
	}
	if got := cfg.PaneCommand(); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Fatalf("PaneCommand fell back to %v", got)
	}
}

// An existing config file must read and write back unchanged: the new keys are
// all omitempty.
func TestLegacyFileRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(PathEnv, path)
	legacy := `{"project_roots":["/src"],"skip_permissions":true}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadFile()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(c)
	if string(raw) != legacy {
		t.Fatalf("round trip = %s, want %s", raw, legacy)
	}
	if got := c.PaneCommand(); !reflect.DeepEqual(got, []string{"claude", claudeSkip}) {
		t.Fatalf("PaneCommand = %v", got)
	}
}

func TestEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(PathEnv, path)
	if err := os.WriteFile(path, []byte(`{"agent":"codex"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(AgentEnv, "gemini")
	t.Setenv(CommandEnv, "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.PaneCommand(); !reflect.DeepEqual(got, []string{"gemini"}) {
		t.Fatalf("HV_AGENT: %v", got)
	}
	t.Setenv(CommandEnv, "bash -l")
	c, _ = Load()
	if got := c.PaneCommand(); !reflect.DeepEqual(got, []string{"bash", "-l"}) {
		t.Fatalf("HV_COMMAND must win: %v", got)
	}
}

func TestChoicesOfferOnlyWhatCanStart(t *testing.T) {
	onPath := map[string]bool{"claude": true, "codex": true, "goose": true}
	look := func(name string) (string, error) {
		if onPath[name] {
			return "/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	cfg := Config{SkipPermissions: true, Agents: map[string]AgentConfig{
		"review": {Command: []string{"claude", "--permission-mode", "plan"}},
		"ghost":  {Command: []string{"not-installed-agent"}},
	}}
	var got []string
	for _, ch := range cfg.Choices(look) {
		got = append(got, ch.Name+"="+strings.Join(ch.Command, " "))
	}
	want := []string{
		"claude=claude " + claudeSkip,
		"review=claude --permission-mode plan " + claudeSkip,
		"codex=codex --dangerously-bypass-approvals-and-sandbox",
		"goose=goose session",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Choices =\n%v\nwant\n%v", got, want)
	}
	if n := cfg.DefaultAgentName(); n != "claude" {
		t.Fatalf("DefaultAgentName = %q", n)
	}
}

func TestStripSkipPermissions(t *testing.T) {
	if got := StripSkipPermissions([]string{"claude", claudeSkip}); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Fatalf("got %v", got)
	}
	if got := StripSkipPermissions([]string{"bash", claudeSkip}); !reflect.DeepEqual(got, []string{"bash", claudeSkip}) {
		t.Fatalf("an unknown program's arguments are not ours to edit: %v", got)
	}
}
