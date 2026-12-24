package respond

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"tuios.dev/harness"
)

// cursorLine is an option line with the menu's cursor on it, as Claude Code
// draws its folder-trust dialog (measured on 2.1.354, testdata/screens/
// trust-folder-2.1.354.txt):
//
//	❯ No, exit
//	  Yes, I trust this folder
//
// The marker set is optionLine's.
var cursorLine = regexp.MustCompile(`^[\s\x{00A0}]*[\x{276F}\x{25B6}\x{203A}>][\s\x{00A0}]+(\S.*)$`)

// CursorMenu reads a menu whose options carry no numbers: a run of lines, one
// of them marked with the cursor, every label starting in the same column.
// Number is the option's position from the top, counting from 1 — it is never
// typed, because nothing on the screen says the menu reads digits; it is how
// far the cursor has to move. Selected marks the cursor's line.
//
// It returns nil unless the screen holds exactly such a run: two options at
// least, exactly one cursor, no numbered line (ParseOptions reads those), no
// more than maxOptions. Like ParseOptions, the LAST qualifying run is the menu.
//
// This is a reading, not a promise. A label that wraps onto a second line reads
// as an extra option, which is why its caller (agentapi's Choose) re-reads the
// screen after moving the cursor and presses enter only once the cursor is seen
// on the option the caller named.
func CursorMenu(lines []string) []Option {
	var best []Option
	var run []string
	flush := func() {
		if opts := cursorRun(run); opts != nil {
			best = opts
		}
		run = nil
	}
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			flush()
			continue
		}
		run = append(run, l)
	}
	flush()
	return best
}

func cursorRun(run []string) []Option {
	if len(run) < 2 || len(run) > maxOptions {
		return nil
	}
	col := -1
	var out []Option
	cursors := 0
	for i, l := range run {
		if optionLine.MatchString(l) {
			return nil
		}
		label, at, selected := "", 0, false
		if m := cursorLine.FindStringSubmatchIndex(l); m != nil {
			label, at, selected = l[m[2]:m[3]], utf8.RuneCountInString(l[:m[2]]), true
			cursors++
		} else {
			at = indent(l)
			label = strings.TrimSpace(l)
		}
		if col >= 0 && at != col {
			return nil
		}
		col = at
		label = harness.CleanPromptLine(label)
		if label == "" {
			return nil
		}
		out = append(out, Option{Number: i + 1, Label: label, Selected: selected})
	}
	if cursors != 1 {
		return nil
	}
	return out
}

// FindOption returns the option whose label is label, compared without case
// and surrounding space. A label is never matched by prefix: the caller has to
// name the option it means, whole.
func FindOption(opts []Option, label string) (Option, bool) {
	want := strings.TrimSpace(label)
	if want == "" {
		return Option{}, false
	}
	for _, o := range opts {
		if strings.EqualFold(strings.TrimSpace(o.Label), want) {
			return o, true
		}
	}
	return Option{}, false
}

// MenuMoves is the arrow keys that take a cursor menu's cursor to target, in
// harness's key vocabulary ("up", "down"); none when it is already there. ok
// is false when the menu has no cursor.
func MenuMoves(opts []Option, target Option) ([]string, bool) {
	cur := -1
	for _, o := range opts {
		if o.Selected {
			cur = o.Number
		}
	}
	if cur < 0 {
		return nil, false
	}
	var keys []string
	for n := cur; n < target.Number; n++ {
		keys = append(keys, "down")
	}
	for n := cur; n > target.Number; n-- {
		keys = append(keys, "up")
	}
	return keys, true
}

// Labels lists the options' labels, quoted, for a refusal that has to say
// what the menu does offer.
func Labels(opts []Option) string {
	parts := make([]string, 0, len(opts))
	for _, o := range opts {
		parts = append(parts, `"`+o.Label+`"`)
	}
	return strings.Join(parts, ", ")
}

// SendKeys presses harness key names on t, in order. It is the delivery half
// of answering a menu whose keys hv worked out itself ([MenuMoves]).
func SendKeys(t Typist, names []string) error { return sendKeys(t, names) }
