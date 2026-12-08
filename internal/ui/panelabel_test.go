package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/session"
)

// Symptom: on Windows the border of an agent's pane read
// `C:\Program Files\nodejs\node.exe`, which names nothing the user knows and
// cut the exit reason off the border.
func TestThePaneBorderNamesTheAgentNotItsInterpreter(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		cmd         []string
		want        string
	}{
		{"api", `C:\Program Files\nodejs\node.exe`, []string{"claude"}, "api · claude"},
		{"api", `C:\Users\me\AppData\Local\Programs\Python\python.exe`, []string{"aider"}, "api · aider"},
		{"api", "python.exe", []string{"aider"}, "api · aider"},
		{"api", "", []string{`C:\tools\codex.cmd`}, "api · codex"},
		{"api", "api", []string{"claude"}, "api · claude"},
		{"api", "claude", []string{"claude"}, "api · claude"},
		{"api", "✳ Fix the login bug", []string{"claude"}, "api · claude · ✳ Fix the login bug"},
		{"shell", "", []string{"pwsh", "-NoLogo"}, "shell · pwsh"},
		{"", "", []string{"claude"}, "claude"},
		{"", "", nil, "a"},
	} {
		s := paneSlot{id: "a", name: tc.name, info: session.PaneInfo{Title: tc.title, Command: tc.cmd}}
		if got := paneName(s); got != tc.want {
			t.Errorf("name %q title %q cmd %v: label %q, want %q", tc.name, tc.title, tc.cmd, got, tc.want)
		}
	}
}

func TestThePaneBorderIsDrawnWithTheAgentLabel(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 25)
	mgr.name = "api"
	mgr.panes[0].Title = `C:\Program Files\nodejs\node.exe`
	pv := openView(t, mgr, 80, 25)
	top := strings.Split(ansi.Strip(pv.render()), "\n")[0]
	if !strings.Contains(top, "api · claude") || strings.Contains(top, "node.exe") {
		t.Fatalf("border: %q", top)
	}
	// The exit reason still fits beside it.
	mgr.panes[0].Exited, mgr.panes[0].ExitCode = true, 2
	pv.sync(t.Context())
	top = strings.Split(ansi.Strip(pv.render()), "\n")[0]
	if !strings.Contains(top, "api · claude · EXITED: failed, exit 2") {
		t.Fatalf("border after exit: %q", top)
	}
}
