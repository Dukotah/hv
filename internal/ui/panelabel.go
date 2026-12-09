package ui

import (
	"strings"

	"github.com/Dukotah/hv/internal/agents"
)

// The name on a pane's border.
//
// It used to be the window title the program set, and on Windows that is very
// often the full path of the interpreter the agent runs under —
// `C:\Program Files\nodejs\node.exe`, `...\python.exe` — which names nothing
// the user recognises and pushes the exit reason off the border. The border now
// leads with what the agent list calls the same agent, "<session> · <agent>",
// and adds the program's own title only when it says something those two do
// not (Claude Code puts the task it is on there).

// paneName is a pane's border label before any exit reason.
func paneName(s paneSlot) string {
	name := s.name
	kind := agentKind(s.info.Command)
	if name == "" {
		name = kind
		kind = ""
	}
	if name == "" {
		name = string(s.id)
	}
	label := name
	if kind != "" && !strings.EqualFold(kind, name) {
		label += " · " + kind
	}
	title := s.info.Title
	if title == "" && s.be != nil {
		if t, ok := s.be.(interface{ Title() string }); ok {
			title = t.Title()
		}
	}
	if meaningfulTitle(title, name, kind) {
		label += " · " + strings.TrimSpace(title)
	}
	return label
}

// agentKind is the short name of the agent a command runs ("claude",
// "codex"), or the program's bare name when it is not an agent hv knows.
func agentKind(cmd []string) string {
	if len(cmd) == 0 {
		return ""
	}
	if a, ok := agents.Identify(cmd); ok {
		return a.Name
	}
	return agents.ExeBase(cmd[0])
}

// meaningfulTitle reports whether a program-set title adds anything to the
// label: not empty, not a path or an executable's file name, and not the name
// or agent already shown.
func meaningfulTitle(title, name, kind string) bool {
	t := strings.TrimSpace(title)
	if t == "" || strings.EqualFold(t, name) || strings.EqualFold(t, kind) {
		return false
	}
	if strings.ContainsAny(t, `/\`) {
		return false
	}
	low := strings.ToLower(t)
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		if strings.HasSuffix(low, ext) {
			return false
		}
	}
	return !strings.EqualFold(agents.ExeBase(t), kind)
}
