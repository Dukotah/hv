package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/fleet"
)

// fakeAgents makes lookPath find exactly these programs, and points the
// config at a file of the test's own, so nothing here reads the user's.
func fakeAgents(t *testing.T, cfgJSON string, onPath ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if cfgJSON != "" {
		if err := os.WriteFile(path, []byte(cfgJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(config.PathEnv, path)
	prevLook, prevDefault := lookPath, defaultPaneCommand
	t.Cleanup(func() { lookPath, defaultPaneCommand = prevLook, prevDefault })
	lookPath = func(name string) (string, error) {
		for _, p := range onPath {
			if p == name {
				return "/bin/" + name, nil
			}
		}
		return "", errors.New("not found")
	}
}

func TestNewSessionBoxPicksAnInstalledAgent(t *testing.T) {
	fakeAgents(t, `{"skip_permissions": true}`, "claude", "codex", "gemini")
	cfg, _ := config.LoadFile()
	mgr := newCreatingManager(t)
	m := newModel(Options{Manager: mgr, Client: "test", PaneCommand: cfg.PaneCommand()})

	m.Update(keyPress("n"))
	if got := m.promptLabel(); !strings.Contains(got, "new claude agent") || !strings.Contains(got, "tab: 1/3") {
		t.Fatalf("the box should name the default and offer the others: %q", got)
	}
	m.Update(keyPress("tab"))
	if got := m.promptLabel(); !strings.Contains(got, "new codex agent") {
		t.Fatalf("after tab: %q", got)
	}
	m.Update(keyPress("shift+tab"))
	m.Update(keyPress("shift+tab"))
	if got := m.promptLabel(); !strings.Contains(got, "new gemini agent") {
		t.Fatalf("shift+tab from the first wraps to the last: %q", got)
	}
	m.Update(keyPress("tab"))
	m.Update(keyPress("tab"))
	_, cmd := m.Update(keyPress("enter"))
	if cmd == nil {
		t.Fatal("enter did nothing")
	}
	if msg, ok := cmd().(newSessionMsg); !ok || msg.Err != nil {
		t.Fatalf("create: %+v", msg)
	}
	got := strings.Join(mgr.spec(t).First.Command, " ")
	if got != "codex --dangerously-bypass-approvals-and-sandbox" {
		t.Fatalf("the pane runs %q: want codex with codex's own skip flag", got)
	}
	if m.mode == modePrompt {
		t.Fatal("the box stayed open")
	}
	// The next box starts on the default again.
	m.Update(keyPress("n"))
	if got := m.pickedCommand(); strings.Join(got, " ") != "claude --dangerously-skip-permissions" {
		t.Fatalf("the next box starts on %v", got)
	}
}

func TestDefaultIsStillOneKeyWithOneAgent(t *testing.T) {
	fakeAgents(t, "", "claude")
	mgr := newCreatingManager(t)
	m := newModel(Options{Manager: mgr, Client: "test"})
	m.Update(keyPress("n"))
	m.Update(keyPress("tab"))
	if got := m.promptLabel(); strings.Contains(got, "tab") {
		t.Fatalf("with one agent there is nothing to choose: %q", got)
	}
	_, cmd := m.Update(keyPress("enter"))
	cmd()
	if got := strings.Join(mgr.spec(t).First.Command, " "); got != strings.Join(defaultPaneCommand, " ") {
		t.Fatalf("the pane runs %q", got)
	}
}

func TestRowsCarryTheirAgent(t *testing.T) {
	for _, c := range []struct {
		harness string
		width   int
		want    string
	}{
		{"codex", 30, "api · codex"},
		{"claude-code", 30, "api · claude"},
		{"gemini-cli", 30, "api · gemini"},
		{"", 30, "api"},
		{"codex", 10, "api"},
	} {
		got := withAgentLabel("api", fleet.Session{Harness: c.harness}, c.width)
		if got != c.want {
			t.Errorf("withAgentLabel(%q, %d) = %q, want %q", c.harness, c.width, got, c.want)
		}
	}
	// The name outranks the agent: a name that would be cut to make room
	// for the label keeps the column and the label goes. Playtesting showed
	// "pt-alp… · claude" beside "pt-alp… · claude" on a 120-column screen.
	long := withAgentLabel(strings.Repeat("x", 40), fleet.Session{Harness: "codex"}, 20)
	if displayWidth(long) > 20 || strings.Contains(long, "codex") {
		t.Fatalf("a long name gives up the label rather than its own text: %q", long)
	}
	if got := withAgentLabel("pt-alpha", fleet.Session{Harness: "claude-code"}, 17); got != "pt-alpha · claude" {
		t.Fatalf("a name that fits keeps the label: %q", got)
	}
}
