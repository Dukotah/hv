package respond

import (
	"regexp"
	"strings"
)

// placeholders are the input-box placeholders a harness draws in an empty box,
// as patterns over one box line. Submatch 1 is what stays (the prompt
// character); the rest of the line is the placeholder.
//
// Claude Code shows `❯ Try "refactor <filepath>"` (and other `Try "…"`
// examples) in a fresh session's empty box. With colour on it is drawn faint
// and the faint-blanked view drops it; under NO_COLOR it is plain text and
// reads as a draft (issue #66). Measured on 2.1.354:
// testdata/screens/idle-nocolor-2.1.354.txt.
var placeholders = map[string]*regexp.Regexp{
	"claude-code": regexp.MustCompile(`^([\s\x{00A0}]*❯)[\s\x{00A0}]+Try "[^"]*"[\s\x{00A0}]*$`),
}

// BlankPlaceholders returns lines with a harness's known empty-box placeholder
// blanked, for a screen drawn with no styling at all, where faint text cannot
// be told from typed text.
//
// Only call it for such a screen. With colour on, the faint test is exact and
// this is not: a person who typed `Try "…"` themselves would have their draft
// read as empty. Under NO_COLOR that is the one draft hv cannot tell from the
// placeholder; every other draft is still refused.
func BlankPlaceholders(harnessID string, lines []string) []string {
	re := placeholders[harnessID]
	out := append([]string(nil), lines...)
	if re == nil {
		return out
	}
	for i, l := range out {
		if m := re.FindStringSubmatchIndex(l); m != nil {
			keep := l[m[2]:m[3]]
			out[i] = keep + strings.Repeat(" ", len([]rune(l))-len([]rune(keep)))
		}
	}
	return out
}
