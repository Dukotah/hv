package input

import (
	"fmt"
	"sort"
	"strings"
)

// ReservedKey is a key the program inside a pane needs to receive itself.
//
// Why is not decoration. A conflict report that says "ctrl+g is taken" tells a
// user nothing; one that says "ctrl+g is Claude Code's open-in-editor" tells
// them what they are about to lose, which is the only thing they can act on.
type ReservedKey struct {
	Key Chord
	Why string
}

// ClaudeCodeReserved is the keys Claude Code's TUI handles itself.
//
// hv's whole premise is that an agent pane is the first-class citizen, so this
// list is a contract, not documentation: TestDefaultKeymapShadowsNoAgentKeys
// asserts the shipped keymap shadows none of it in passthrough mode. If a
// future binding lands on one of these, that test fails before a user
// discovers that ctrl+c no longer interrupts their agent.
//
// The first five are the ones the roadmap names explicitly. The rest are the
// readline line-editing set that every agent prompt implements, listed because
// the cheap mistake is not binding ctrl+c — nobody does that on purpose — it is
// binding ctrl+a or ctrl+w for an hv action and breaking line editing for
// everything that runs in a pane, agent or shell.
func ClaudeCodeReserved() []ReservedKey {
	return []ReservedKey{
		{MustParseChord("ctrl+g"), "Claude Code: edit the prompt in your editor"},
		{MustParseChord("ctrl+c"), "Claude Code: interrupt / clear the prompt; SIGINT for anything else in a pane"},
		{MustParseChord("ctrl+d"), "Claude Code: exit; EOF for anything else in a pane"},
		{MustParseChord("shift+tab"), "Claude Code: cycle permission mode (auto-accept / plan)"},
		{MustParseChord("esc"), "Claude Code: interrupt the current turn; the universal cancel key"},

		{MustParseChord("tab"), "Claude Code: completion"},
		{MustParseChord("enter"), "Claude Code: submit"},
		{MustParseChord("up"), "Claude Code: previous prompt in history"},
		{MustParseChord("down"), "Claude Code: next prompt in history"},
		{MustParseChord("ctrl+r"), "Claude Code: expand the transcript; reverse history search in a shell"},
		{MustParseChord("ctrl+l"), "clear the screen"},
		{MustParseChord("ctrl+a"), "readline: start of line"},
		{MustParseChord("ctrl+e"), "readline: end of line"},
		{MustParseChord("ctrl+b"), "readline: back one character"},
		{MustParseChord("ctrl+f"), "readline: forward one character"},
		{MustParseChord("ctrl+k"), "readline: kill to end of line"},
		{MustParseChord("ctrl+u"), "readline: kill the line"},
		{MustParseChord("ctrl+w"), "readline: kill the previous word"},
		{MustParseChord("ctrl+y"), "readline: yank"},
		{MustParseChord("ctrl+t"), "readline: transpose characters"},
		{MustParseChord("ctrl+v"), "Claude Code: paste an image; readline: quoted insert"},
		{MustParseChord("ctrl+z"), "suspend (SIGTSTP)"},
	}
}

// GeminiCLIReserved lists default shortcuts from
// https://geminicli.com/docs/reference/keyboard-shortcuts/.
// Each comment gives the command ID in that reference.
func GeminiCLIReserved() []ReservedKey {
	return []ReservedKey{
		{MustParseChord("ctrl+t"), "Gemini CLI: toggle full todo list"},                                         // app.showFullTodos
		{MustParseChord("ctrl+s"), "Gemini CLI: toggle mouse mode"},                                             // app.toggleMouseMode
		{MustParseChord("ctrl+o"), "Gemini CLI: expand/collapse blocks outside alternate buffer"},               // app.showMoreLines
		{MustParseChord("ctrl+g"), "Gemini CLI: edit the prompt in an external editor"},                         // input.openExternalEditor
		{MustParseChord("ctrl+c"), "Gemini CLI: cancel / clear the prompt; SIGINT for anything else in a pane"}, // basic.quit
		{MustParseChord("ctrl+d"), "Gemini CLI: exit on empty prompt; EOF for anything else in a pane"},         // basic.exit
		{MustParseChord("ctrl+r"), "Gemini CLI: reverse history search"},                                        // history.search.start
		{MustParseChord("ctrl+z"), "Gemini CLI: undo"},                                                          // edit.undo
		{MustParseChord("ctrl+k"), "Gemini CLI: delete to end of line"},                                         // edit.deleteRightAll
		{MustParseChord("ctrl+u"), "Gemini CLI: delete to start of line"},                                       // edit.deleteLeftAll
		{MustParseChord("ctrl+w"), "Gemini CLI: delete previous word"},                                          // edit.deleteWordLeft
		{MustParseChord("ctrl+a"), "Gemini CLI: move to start of line"},                                         // cursor.home
		{MustParseChord("ctrl+e"), "Gemini CLI: move to end of line"},                                           // cursor.end
		{MustParseChord("ctrl+p"), "Gemini CLI: previous item in history"},                                      // history.previous
		{MustParseChord("ctrl+n"), "Gemini CLI: next item in history"},                                          // history.next
		{MustParseChord("ctrl+v"), "Gemini CLI: paste"},                                                         // input.paste
	}
}

// Conflict is one shadowed key.
type Conflict struct {
	// Key is the shadowed chord.
	Key Chord
	// Mode is where the shadowing happens. Only modes whose
	// [Mode.PassesUnclaimed] is true can shadow anything, so in practice this
	// is [ModePassthrough].
	Mode Mode
	// Action is hv's binding that took the key. [ActEnterCommand] means the
	// prefix itself is the problem.
	Action Action
	// Why is the [ReservedKey].Why of the key that was taken.
	Why string
}

// Error renders a conflict as one line, so a []Conflict joins into a usable
// message and a test failure reads.
func (c Conflict) Error() string {
	return fmt.Sprintf("%s is bound to %q in %s mode, but %s", c.Key, c.Action, c.Mode, c.Why)
}

// Conflicts reports every reserved key the keymap would take away from the
// program in a pane.
//
// It checks exactly the modes whose [Mode.PassesUnclaimed] is true, and that
// restriction is the design, not a shortcut:
//
//   - In passthrough a binding is a tax. The user did not ask for hv, they
//     pressed a key meant for their agent, and hv ate it. That is a conflict.
//   - In command or copy mode a binding is not a tax. The user pressed the
//     prefix one keystroke ago, which is an explicit "this one is for hv", and
//     the agent never sees the key. ctrl+b scrolling a page in copy mode does
//     not stop readline from seeing ctrl+b in the prompt.
//
// Reporting command-mode bindings as conflicts would have made the report
// useless — it would list half of hv's keymap — and would have pushed the
// design towards fewer hv bindings, which is not where the cost is.
//
// The result is sorted by key so it is stable to print and to diff in a test.
func (k *Keymap) Conflicts(reserved []ReservedKey) []Conflict {
	index := make(map[Chord]string, len(reserved))
	for _, r := range reserved {
		index[r.Key] = r.Why
	}

	var out []Conflict
	for _, m := range []Mode{ModePassthrough, ModeCommand, ModeCopy} {
		if !m.PassesUnclaimed() {
			continue
		}
		if why, bad := index[k.Prefix]; bad {
			out = append(out, Conflict{Key: k.Prefix, Mode: m, Action: ActEnterCommand, Why: why})
		}
		for _, pb := range k.bindings {
			if !pb.b.Modes.Has(m) {
				continue
			}
			for _, c := range pb.keys {
				if why, bad := index[c]; bad {
					out = append(out, Conflict{Key: c, Mode: m, Action: pb.b.Act, Why: why})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Mode != out[j].Mode {
			return out[i].Mode < out[j].Mode
		}
		return out[i].Key.String() < out[j].Key.String()
	})
	return out
}

// Shadows reports whether one specific chord would be taken from the pane in a
// mode that otherwise passes it. This is the single-key question a config
// loader asks before accepting a user's rebind.
func (k *Keymap) Shadows(c Chord) bool {
	if c == k.Prefix {
		return true
	}
	for _, pb := range k.bindings {
		for _, m := range pb.b.Modes.Modes() {
			if !m.PassesUnclaimed() {
				continue
			}
			for _, key := range pb.keys {
				if key == c {
					return true
				}
			}
		}
	}
	return false
}

// PassthroughClaims lists every key the keymap takes from the pane, which is
// the number a user should be able to check at a glance. hv's default is one.
func (k *Keymap) PassthroughClaims() []Chord {
	out := []Chord{k.Prefix}
	for _, pb := range k.bindings {
		claimed := false
		for _, m := range pb.b.Modes.Modes() {
			if m.PassesUnclaimed() {
				claimed = true
			}
		}
		if !claimed {
			continue
		}
		out = append(out, pb.keys...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// ConflictError joins conflicts into one error, or nil when there are none.
// A config loader returns this; hv refuses to start on a keymap that eats the
// agent's keys rather than starting and surprising the user later.
func ConflictError(cs []Conflict) error {
	if len(cs) == 0 {
		return nil
	}
	lines := make([]string, 0, len(cs))
	for _, c := range cs {
		lines = append(lines, "  "+c.Error())
	}
	return fmt.Errorf("input: keymap shadows %d key(s) the agent needs:\n%s",
		len(cs), strings.Join(lines, "\n"))
}
