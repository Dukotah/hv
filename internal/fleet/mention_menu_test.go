package fleet

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Issue #33: with Claude Code's @-mention menu open, the bundled spinner rule
// (`^\s*[*·✢✳✶✻✽]\s+\S.*…(?:\s+\(\d+[smh]|\s*$)`) matched the menu's agent row,
// "    * test-runner (agent) – Runs the project's … f…", which starts with * and
// is cut short with an ellipsis, and hv called an agent at rest "working".
//
// The working screens are here so the fix cannot over-match: a real spinner,
// with or without the interrupt footer, still reads as working.
func TestMentionMenuIsNotATurn(t *testing.T) {
	fixture := func(name string) []string {
		_, _, lines := readScreenFixture(t, filepath.Join("testdata", "screens", name+".txt"))
		return lines
	}
	rule := strings.Repeat("─", 100)
	for _, tc := range []struct {
		name   string
		screen []string
		want   State
	}{
		// Measured on Claude Code 2.1.325.
		{"menu open at rest", fixture("claude-code-2.1.325-at-menu"), StateIdle},
		{"menu open over a running turn", fixture("claude-code-2.1.325-at-menu-during-turn"), StateIdle},
		{"real spinner with the interrupt footer", fixture("claude-code-2.1.325-working"), StateWorking},

		// The spinner line alone, as in harness's claude-code-working-spinner-only
		// corpus screen, with an @-mention typed in the box but no menu drawn: the
		// spinner sits at column 0 and is not a menu row.
		{"spinner only, @ in the box, no menu", []string{
			"⏺ Update(main.go)",
			"",
			"* Cogitating… (3s · ↓ 212 tokens)",
			"",
			rule,
			"❯ look at @main.go",
			rule,
			"  ⏵⏵ auto mode on (shift+tab to cycle)",
		}, StateWorking},
		// The spinner directly on the rule, with nothing between: still a turn.
		{"spinner on the rule, @ in the box", []string{
			"✻ Thinking… (12s · ↑ 1.2k tokens)",
			rule,
			"❯ @",
			rule,
			"  ⏵⏵ auto mode on (shift+tab to cycle)",
		}, StateWorking},
		// Rows shaped like the menu but no @-mention in the box: not the menu,
		// so the bundled reading stands.
		{"menu-shaped rows, no @ in the box", []string{
			"    * test-runner (agent) – Runs the project's test suite after a change, reads every f…",
			rule,
			"❯ hello",
			rule,
			"  ⏵⏵ auto mode on (shift+tab to cycle)",
		}, StateWorking},
		// The live-turn footer still wins with the menu open.
		{"menu open with the interrupt footer", []string{
			"    + .claude/agents/test-runner.md",
			"    * test-runner (agent) – Runs the project's test suite after a change, reads every f…",
			rule,
			"❯ @test",
			rule,
			"  ⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt",
		}, StateWorking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := testHarnessSource(t, nil, func(context.Context, Session) ([]string, bool) { return tc.screen, true })
			sess := src.SessionAs(context.Background(), "claude-code", "test", Proc{PID: 1})
			if sess.State != tc.want {
				t.Fatalf("reads as %s (%s), want %s", sess.State, sess.StateReason, tc.want)
			}
		})
	}
}

// The mask only blanks the menu's rows: the screen keeps its length, every
// other line is untouched, and a harness other than Claude Code is never
// touched at all.
func TestMaskMentionMenu(t *testing.T) {
	rule := strings.Repeat("─", 20)
	screen := []string{
		"⏺ done",
		"    + go.mod",
		"    * test-runner (agent) – Runs the tests…",
		rule,
		"❯ @te",
		rule,
		"  footer",
	}
	got := MaskMentionMenu("claude-code", screen)
	want := []string{"⏺ done", "", "", rule, "❯ @te", rule, "  footer"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("masked:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if screen[2] == "" {
		t.Fatal("the caller's screen was modified")
	}
	if other := MaskMentionMenu("codex", screen); strings.Join(other, "\n") != strings.Join(screen, "\n") {
		t.Fatalf("masked a screen for another harness: %q", other)
	}
}
