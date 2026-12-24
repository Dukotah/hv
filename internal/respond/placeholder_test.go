package respond

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Dukotah/hv/internal/fleet"
)

// Issue #66, on the measured NO_COLOR screen: read as it is, the placeholder is
// a draft; with it blanked, the box is empty and the agent is at rest.
func TestUnstyledPlaceholderIsNotADraft(t *testing.T) {
	lines := screen(t, "idle-nocolor-2.1.354")
	sess := claudeSession()

	p := peekerOn(t, lines)
	r, _ := p.Rest(context.Background(), sess)
	if r.AtRest || !r.Draft {
		t.Fatalf("without the fallback Rest = %+v, want the placeholder read as a draft (the bug)", r)
	}

	shown := BlankPlaceholders("claude-code", lines)
	p.Shown = func(context.Context, fleet.Session) ([]string, bool) { return shown, true }
	r, _ = p.Rest(context.Background(), sess)
	if !r.AtRest {
		t.Fatalf("with the placeholder blanked Rest = %+v, want at rest", r)
	}
}

func TestBlankPlaceholdersTouchesOnlyThePlaceholder(t *testing.T) {
	in := []string{`❯ Try "refactor <filepath>"`, `❯ hello there`, `❯ Try "x" now`, `Try "refactor <filepath>"`, `  ❯ Try "how does <filepath> work?"  `}
	got := BlankPlaceholders("claude-code", in)
	want := []string{"❯", `❯ hello there`, `❯ Try "x" now`, `Try "refactor <filepath>"`, "  ❯"}
	for i := range want {
		if strings.TrimRight(got[i], " ") != want[i] || utf8.RuneCountInString(got[i]) != utf8.RuneCountInString(in[i]) {
			t.Errorf("line %d: %q, want %q", i, got[i], want[i])
		}
	}
	if in[0] != `❯ Try "refactor <filepath>"` {
		t.Error("BlankPlaceholders changed its input")
	}
	if got := BlankPlaceholders("codex", in); got[0] != in[0] {
		t.Errorf("a harness with no known placeholder was changed: %q", got[0])
	}
}
