package pane

import (
	"strings"
	"testing"
)

// claudeTitle is the sequence that broke every Claude Code pane: U+2733 is
// E2 9C B3, and 0x9C is the 8-bit String Terminator.
const claudeTitle = "\x1b]0;✳ Claude Code\x07"

func TestATitleContainingByte9CIsATitleAndNotText(t *testing.T) {
	v := NewVT(40, 4, 0)
	defer v.Close()
	if _, err := v.Write([]byte("prompt> " + claudeTitle + "ok")); err != nil {
		t.Fatal(err)
	}
	if got, want := v.Title(), "✳ Claude Code"; got != want {
		t.Errorf("Title() = %q, want %q", got, want)
	}
	screen := v.Render()
	if strings.Contains(screen, "Claude Code") {
		t.Errorf("the title leaked into the grid:\n%s", screen)
	}
	if !strings.Contains(screen, "prompt> ok") {
		t.Errorf("text around the title was disturbed:\n%s", screen)
	}
}

// The same sequence, split at every possible byte: a PTY read can end anywhere.
func TestTheGuardSurvivesAnySplit(t *testing.T) {
	stream := []byte("a" + claudeTitle + "b\x1b[1mc\x1b[m\x1b]2;plain\x1b\\d")
	for cut := 0; cut <= len(stream); cut++ {
		v := NewVT(40, 4, 0)
		if _, err := v.Write(stream[:cut]); err != nil {
			t.Fatal(err)
		}
		if _, err := v.Write(stream[cut:]); err != nil {
			t.Fatal(err)
		}
		if got := v.Title(); got != "plain" {
			t.Errorf("cut %d: Title() = %q, want the last title set", cut, got)
		}
		if !strings.Contains(stripSGR(v.Render()), "abcd") {
			t.Errorf("cut %d: grid = %q, want abcd", cut, v.Render())
		}
		v.Close()
	}
}

func TestOrdinarySequencesPassThroughUntouched(t *testing.T) {
	var g oscGuard
	for _, in := range []string{
		"plain text",
		"\x1b[31mred\x1b[m",
		"\x1b]0;ascii title\x07",
		"\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\",
		"\x1b]52;c;aGVsbG8=\x07",
		"\x1bPq#0;2;0;0;0\x1b\\",
	} {
		called := false
		got := string(g.filter([]byte(in), func(string) { called = true }))
		if got != in {
			t.Errorf("filter(%q) = %q, want it unchanged", in, got)
		}
		if called {
			t.Errorf("filter(%q) delivered a title itself; the emulator should have", in)
		}
	}
}

func stripSGR(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == 0x1b:
			in = true
		case in && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'):
			in = false
		case !in:
			b.WriteRune(r)
		}
	}
	return b.String()
}
