package respond

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"tuios.dev/harness"
)

// Option is one numbered choice on an agent's menu, as it appears on the
// screen.
//
// Number is what gets typed; Label is the option's text, cleaned with
// harness.CleanPromptLine so the box drawing and the selection marker a TUI
// paints around it are not part of what hv shows or matches on. Selected
// records that the TUI's own cursor was on this option when the screen was
// read, which is the default the human would get by pressing enter and is
// therefore worth showing — hv never relies on it, because the cursor moves.
type Option struct {
	Number   int    `json:"number"`
	Label    string `json:"label"`
	Selected bool   `json:"selected,omitempty"`
}

// maxOptions bounds the list. A real agent menu is three or four entries; a
// screen that yields dozens is a transcript full of numbered lines, not a menu,
// and an unbounded list would be a denial of service on the UI that renders it.
const maxOptions = 12

// optionLine matches a numbered option as the bundled manifests' own comments
// draw it:
//
//	❯ 1. Yes
//	  2. Yes, and don't ask again for: go test:*
//	  3. No, and tell Claude what to do differently (esc)
//
// The marker set is the one harness.CleanPromptLine strips (❯ ▶ ›) plus a bare
// ">", because that is the vocabulary the manifests were written against.
var optionLine = regexp.MustCompile(`^[\s\x{00A0}]*([\x{276F}\x{25B6}\x{203A}>])?[\s\x{00A0}]*([0-9]{1,2})[.)][\s\x{00A0}]+(\S.*)$`)

// ParseOptions reads the numbered options off lines, lowest number first.
//
// It is the one piece of prompt parsing this package does itself: harness
// decides which rule matched, what kind of prompt it is, which actions answer
// it and which bytes each action sends, but it exposes no API that enumerates a
// menu's options, and "choose" (harness.ChooseDigit) is meaningless without
// them. See gaps in the lane report.
//
// A menu is a CONTIGUOUS run of numbered lines, and the one being asked is the
// LAST such run on the screen. That rule is not cosmetic: an agent's prompt
// routinely quotes a numbered list of its own ("Here is Claude's plan: 1. ...
// 2. ...") directly above the menu that answers it, and reading the two as one
// list would make "choose 2" type the number of a plan step. A run that starts
// at 1 is preferred over one that does not, because a menu starts at 1 and a
// quoted fragment often does not.
//
// An option whose label is too long for the terminal wraps onto the next line,
// indented under its own text. Such a line continues the option above it
// rather than ending the run, so a menu drawn at 80 columns does not lose every
// option after its first long one. Only a line indented further than that
// option's number counts; anything at or left of it (the question, a footer, a
// box border) ends the run as before.
//
// Duplicates inside a run keep the first line seen, so a menu redrawn over its
// own transcript reports each option once. A line whose label cleans away to
// nothing is dropped: it is chrome, not a choice.
func ParseOptions(lines []string) []Option {
	var runs [][]Option
	var cur []Option
	numCol := -1 // the column the last option's number starts at
	flush := func() {
		if len(cur) > 0 {
			runs = append(runs, cur)
			cur = nil
		}
		numCol = -1
	}
	for _, line := range lines {
		idx := optionLine.FindStringSubmatchIndex(line)
		if idx == nil {
			// A blank line inside a menu is a redraw artefact rather than the
			// end of it; anything else ends the run, unless it is the wrapped
			// tail of the option above.
			if strings.TrimSpace(line) == "" {
				continue
			}
			if len(cur) > 0 && numCol >= 0 && indent(line) > numCol {
				last := &cur[len(cur)-1]
				if more := harness.CleanPromptLine(line); more != "" {
					last.Label += " " + more
				}
				continue
			}
			flush()
			continue
		}
		m := []string{line[idx[0]:idx[1]], "", line[idx[4]:idx[5]], line[idx[6]:idx[7]]}
		if idx[2] >= 0 {
			m[1] = line[idx[2]:idx[3]]
		}
		numCol = utf8.RuneCountInString(line[:idx[4]])
		n, err := strconv.Atoi(m[2])
		if err != nil || n <= 0 {
			flush()
			continue
		}
		label := harness.CleanPromptLine(m[3])
		if label == "" {
			flush()
			continue
		}
		dup := false
		for _, o := range cur {
			if o.Number == n {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		cur = append(cur, Option{Number: n, Label: label, Selected: m[1] != ""})
	}
	flush()
	if len(runs) == 0 {
		return nil
	}
	pick := runs[len(runs)-1]
	for i := len(runs) - 1; i >= 0; i-- {
		if startsAtOne(runs[i]) {
			pick = runs[i]
			break
		}
	}
	out := append([]Option(nil), pick...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	if len(out) > maxOptions {
		out = out[:maxOptions]
	}
	return out
}

func startsAtOne(run []Option) bool {
	for _, o := range run {
		if o.Number == 1 {
			return true
		}
	}
	return false
}

// matchOption finds the lowest-numbered option whose label starts with the
// manifest's option prefix. harness lowercases and trims Answer.Option when the
// manifest loads, so the comparison is on the lowercased label.
//
// The prefix discipline is the manifest's, and it is load-bearing: claude-code
// offers approve_always only while an option starting "yes, " is on the screen,
// so that on a menu with only Yes and No the answer is not offered at all
// rather than pressing 2 for No.
func matchOption(opts []Option, prefix string) (Option, bool) {
	if prefix == "" {
		return Option{}, false
	}
	for _, o := range opts {
		if strings.HasPrefix(strings.ToLower(o.Label), prefix) {
			return o, true
		}
	}
	return Option{}, false
}

// maxDigitOption is the highest option number hv will type for
// answers.choose = "digit", and the guard is a safety property, not a limit of
// convenience.
//
// A TUI menu acts on the FIRST digit it receives: on a menu of eleven entries,
// typing "1" then "0" to pick option 10 selects option 1 and then throws the
// "0" away. That is an answer the human did not choose, which is the one thing
// this package exists to make impossible — and on a permission prompt option 1
// is routinely "Yes". harness's ChooseDigit says "the option's number, typed as
// digits" and so permits more, but hv cannot verify that a given TUI buffers
// digits, so it offers no choose answer for a two-digit option. The option is
// still listed, so a human can see it and answer it in the pane, and
// [Responder.Respond] refuses it with ErrNotOffered rather than mistyping it.
const maxDigitOption = 9

// digitKeys is an option number as the key names that type it, and false when
// the number cannot be typed as a single digit. See [maxDigitOption].
func digitKeys(n int) ([]string, bool) {
	if n < 1 || n > maxDigitOption {
		return nil, false
	}
	return []string{strconv.Itoa(n)}, true
}

// indent is how many columns of leading space a line has.
func indent(line string) int {
	n := 0
	for _, r := range line {
		if !unicode.IsSpace(r) {
			break
		}
		n++
	}
	return n
}
