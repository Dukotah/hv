package ui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// The empty list is the first screen a new user sees, and nobody testing on a
// machine with agents running ever sees it. So every case is pinned here.
func TestTheEmptyListTellsAFirstTimeUserWhatToDo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		p     onPath
		panes bool
		want  []string
		not   []string
	}{
		{"nothing installed", onPath{missing: "claude"}, true,
			[]string{"n   start an agent in this folder", "o   open one of your projects", "no agent CLI is on your PATH", "npm install -g @anthropic-ai/claude-code", "npm install -g @openai/codex"},
			[]string{"agents on your PATH"}},
		{"claude installed", onPath{found: []string{"claude"}}, true,
			[]string{"n   start", "o   open", "agent on your PATH: claude"},
			[]string{"install"}},
		{"several installed", onPath{found: []string{"claude", "codex", "gemini"}}, true,
			[]string{"agents on your PATH: claude, codex, gemini", "n starts claude", "tab"},
			nil},
		{"default missing, another installed", onPath{found: []string{"codex"}, missing: "claude"}, true,
			[]string{"n starts claude, which is not on your PATH", "pick one that is: codex"},
			nil},
		{"no panes: no o", onPath{found: []string{"claude"}}, false,
			[]string{"n   start a background agent"},
			[]string{"o   open"}},
	} {
		head, detail := firstRun(tc.p, tc.panes)
		all := head + "\n" + strings.Join(detail, "\n")
		if head != "no agents running yet." {
			t.Errorf("%s: head %q", tc.name, head)
		}
		for _, w := range tc.want {
			if !strings.Contains(all, w) {
				t.Errorf("%s: missing %q in:\n%s", tc.name, w, all)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(all, n) {
				t.Errorf("%s: should not say %q:\n%s", tc.name, n, all)
			}
		}
		// The two keys come first, on adjacent lines, ahead of anything else.
		if !strings.HasPrefix(detail[0], "n   ") {
			t.Errorf("%s: the keys are not the first thing said: %q", tc.name, detail[0])
		}
	}
}

// And the real screen, with PATH faked: the keys and the agents are drawn, at
// 80x24 and in a window too narrow for the preview.
func TestTheEmptyListScreenNamesTheAgentsOnPath(t *testing.T) {
	old := lookPath
	t.Cleanup(func() { lookPath = old })
	installed := map[string]bool{"claude": true, "codex": true}
	lookPath = func(exe string) (string, error) {
		if installed[exe] {
			return "/usr/bin/" + exe, nil
		}
		return "", errors.New("not found")
	}
	for _, w := range []int{60, 80, 120} {
		mgr := newFakeManager(t, 0, w, 24)
		m := newModel(Options{Manager: mgr, Client: "test", PaneCommand: []string{"claude"}})
		m.annotator = nil
		m.cfg.NoBanner = true
		m.width, m.height = w, 24
		m.lastOK = time.Now()
		out := ansi.Strip(m.render())
		for _, want := range []string{"no agents running yet", "n   start an agent in this folder", "o   open one of your projects", "claude, codex"} {
			if !strings.Contains(out, want) {
				t.Fatalf("w=%d: missing %q in:\n%s", w, want, out)
			}
		}
	}

	installed = map[string]bool{}
	m := newModel(Options{Manager: newFakeManager(t, 0, 80, 24), PaneCommand: []string{"claude"}})
	m.annotator = nil
	m.width, m.height = 80, 24
	m.lastOK = time.Now()
	if out := ansi.Strip(m.render()); !strings.Contains(out, "npm install -g @anthropic-ai/claude-code") {
		t.Fatalf("with no agent installed the screen does not say what to install:\n%s", out)
	}
}
