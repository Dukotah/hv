package fleet

import (
	"regexp"
	"strings"
)

// Claude Code's @-mention menu is not a turn (issue #33).
//
// With "@" typed in the input box, Claude Code draws a menu of files and agents
// on the rows just above the box, measured on 2.1.325:
//
//	    + .claude/agents/test-runner.md
//	    * test-runner (agent) – Runs the project's test suite after a change, reads every f…
//	    + /tmp/demo/.claude/agents/test-runner.md
//	────────────────────────────────────────────────────────────
//	❯ @test
//	────────────────────────────────────────────────────────────
//	  ⏵⏵ auto mode on (shift+tab to cycle)
//
// An agent row starts with "*" and is cut short with "…", which is exactly the
// shape of the bundled claude-code manifest's spinner rule
// (`^\s*[*·✢✳✶✻✽]\s+\S.*…(?:\s+\(\d+[smh]|\s*$)`), so an agent at rest read as
// working for as long as the menu was open.
//
// This is not a second classifier. It decides no state: it blanks the menu's
// rows, and the bundled rules then read what is left, so whatever they say
// (idle on the empty-box rule, working on the live-turn footer, needs_input on
// a form) is still harness's word. It is deliberately narrow, and a screen it
// does not recognise is passed through unchanged:
//
//   - only for claude-code;
//   - only when the input box (between the last two horizontal rules) holds an
//     @-mention word, which is what opens the menu;
//   - only the unbroken run of indented "+ "/"* " rows directly on top of the
//     box's upper rule. Claude Code's spinner sits at column 0 with a blank line
//     under it, so it is never one of those rows.
//
// Claude Code draws the menu over the spinner line and drops "esc to interrupt"
// from the footer while the menu is open, so a turn that runs under an open menu
// leaves nothing on the screen to show it, and reads as idle. The box then holds
// the "@" a person is typing, which is a draft, so nothing is delivered into it.
// The upstream fix belongs in the manifest; see the issue.

// mentionWord is an @-mention being typed in the input box: an "@" at the start
// of the box text or after a space, NBSP or the prompt character.
var mentionWord = regexp.MustCompile(`(?:^|[\s\x{00A0}❯])@`)

// mentionRow is one row of the menu: indented, then "+" (a file) or "*" (an
// agent), a space and the entry.
var mentionRow = regexp.MustCompile(`^[ \x{00A0}]{2,}[+*][ \x{00A0}]+\S`)

// MaskMentionMenu returns tail with the rows of Claude Code's open @-mention
// menu blanked, for the harness rules to read. Any other screen, or any other
// harness, comes back as it was. tail itself is never modified, and the result
// has the same length, line for line.
func MaskMentionMenu(id string, tail []string) []string {
	if id != "claude-code" {
		return tail
	}
	top, bottom, ok := boxRules(tail)
	if !ok {
		return tail
	}
	mention := false
	for _, l := range tail[top+1 : bottom] {
		if mentionWord.MatchString(strings.TrimLeft(l, "  ")) {
			mention = true
			break
		}
	}
	if !mention {
		return tail
	}
	first := top
	for first > 0 && mentionRow.MatchString(tail[first-1]) {
		first--
	}
	if first == top {
		return tail
	}
	out := append([]string(nil), tail...)
	for i := first; i < top; i++ {
		out[i] = ""
	}
	return out
}

// boxRules finds the input box: the last two horizontal rules on the screen,
// with at least one line between them.
func boxRules(tail []string) (top, bottom int, ok bool) {
	bottom = -1
	for i := len(tail) - 1; i >= 0; i-- {
		if !strings.HasPrefix(strings.TrimSpace(tail[i]), "───") {
			continue
		}
		if bottom < 0 {
			bottom = i
			continue
		}
		if bottom-i < 2 {
			return -1, -1, false
		}
		return i, bottom, true
	}
	return -1, -1, false
}
