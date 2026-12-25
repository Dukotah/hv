package input

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Dukotah/hv/internal/pane"
)

// Mode is an input mode. Modes are the mechanism that lets hv have bindings at
// all without taking keys away from the agent in the pane.
type Mode uint8

// The modes.
const (
	// ModePassthrough is the default and where a pane spends its life. Exactly
	// one key is claimed here — [Keymap.Prefix] — and every other key goes
	// straight to the program in the pane, modifiers and all. This is the
	// roadmap's commitment and the reason [Keymap.Conflicts] exists.
	ModePassthrough Mode = iota

	// ModeCommand is hv's own keyboard, entered only by the prefix. Keys here
	// are hv's because the user just said so, one keystroke ago; the agent sees
	// none of them, and that is not a shadowing bug because it is not
	// ambiguous.
	ModeCommand

	// ModeCopy is scrollback navigation and selection. It is a mode rather than
	// prefixed bindings because scrolling is repetitive: prefix-per-line would
	// be unusable.
	ModeCopy
)

var modeNames = map[Mode]string{
	ModePassthrough: "passthrough",
	ModeCommand:     "command",
	ModeCopy:        "copy",
}

// String names the mode.
func (m Mode) String() string {
	if s, ok := modeNames[m]; ok {
		return s
	}
	return fmt.Sprintf("mode(%d)", uint8(m))
}

// PassesUnclaimed reports whether a key no binding claimed is handed to the
// program in the pane.
//
// This is the predicate that makes shadow detection mechanical: a binding can
// only steal a key from the agent in a mode that would otherwise have passed
// it, so [Keymap.Conflicts] checks exactly the modes where this is true.
func (m Mode) PassesUnclaimed() bool { return m == ModePassthrough }

// ModeSet is which modes a binding is live in. A bitmask, so a binding declares
// its own scope instead of being buried under a case label — the same shape as
// the Console's table in internal/ui/keys.go, for the same reason.
type ModeSet uint8

// Mode sets.
const (
	InPassthrough ModeSet = 1 << ModePassthrough
	InCommand     ModeSet = 1 << ModeCommand
	InCopy        ModeSet = 1 << ModeCopy

	InAll = InPassthrough | InCommand | InCopy
)

// Has reports whether the set contains m.
func (s ModeSet) Has(m Mode) bool { return s&(1<<m) != 0 }

// Modes lists the set's modes in order, for help output and error messages.
func (s ModeSet) Modes() []Mode {
	out := make([]Mode, 0, 3)
	for _, m := range []Mode{ModePassthrough, ModeCommand, ModeCopy} {
		if s.Has(m) {
			out = append(out, m)
		}
	}
	return out
}

// Action is an hv intent. Strings, not ints, so a failing test prints
// "pane.split.right" rather than "7".
type Action string

// The actions. This list and the table in [DefaultBindings] are the only two
// places an action appears; there is no switch to keep in step.
const (
	// ActNone is "nothing happened". It is what an unclaimed key in a mode that
	// does not pass resolves to.
	ActNone Action = ""

	// ActEnterCommand and ActSendPrefix are the prefix's two meanings:
	// pressing it enters command mode, pressing it again sends it literally to
	// the pane (tmux's send-prefix). Without the second one the prefix key
	// would be permanently unavailable to the agent, which is the exact tax
	// this design refuses to charge.
	ActEnterCommand Action = "mode.command"
	ActSendPrefix   Action = "prefix.send"
	ActCancel       Action = "mode.cancel"
	ActEnterCopy    Action = "mode.copy"

	ActSplitRight Action = "pane.split.right"
	ActSplitDown  Action = "pane.split.down"
	ActClosePane  Action = "pane.close"
	ActRestart    Action = "pane.restart"
	ActZoom       Action = "pane.zoom"
	ActFocusLeft  Action = "focus.left"
	ActFocusDown  Action = "focus.down"
	ActFocusUp    Action = "focus.up"
	ActFocusRight Action = "focus.right"
	ActFocusNext  Action = "focus.next"
	ActFocusPane  Action = "focus.pane" // Arg = the digit pressed

	ActResizeLeft  Action = "pane.resize.left"
	ActResizeDown  Action = "pane.resize.down"
	ActResizeUp    Action = "pane.resize.up"
	ActResizeRight Action = "pane.resize.right"

	ActNextSession Action = "session.next"
	ActPrevSession Action = "session.prev"
	ActWorkspaces  Action = "workspaces"
	ActConsole     Action = "console"
	ActGrid        Action = "grid"
	ActDetach      Action = "detach"
	ActHelp        Action = "help"

	ActScrollUp       Action = "scroll.up"
	ActScrollDown     Action = "scroll.down"
	ActScrollPageUp   Action = "scroll.pageup"
	ActScrollPageDown Action = "scroll.pagedown"
	ActScrollTop      Action = "scroll.top"
	ActScrollBottom   Action = "scroll.bottom"
	ActSelectStart    Action = "select.start"
	ActCopySelection  Action = "select.copy"
	ActPasteClipboard Action = "clipboard.paste"

	ActSearchForward  Action = "search.forward"
	ActSearchBackward Action = "search.backward"
	ActSearchNext     Action = "search.next"
	ActSearchPrev     Action = "search.prev"
)

// After is what happens to the mode once a binding fires.
type After uint8

// Mode transitions.
const (
	// AfterDefault is one keystroke per prefix in command mode (so the prefix
	// is not sticky and the agent gets the keyboard back immediately), and
	// stay-put in copy mode (so scrolling repeats).
	AfterDefault After = iota
	// AfterStay keeps the current mode: used by the resize keys, which are
	// held down.
	AfterStay
	// AfterExit returns to [ModePassthrough].
	AfterExit
	// AfterCopy enters [ModeCopy].
	AfterCopy
)

// Binding is one row of the keymap AND one row of the help view.
//
// There is no second list. [Keymap.Resolve] walks these and [Keymap.HelpRows]
// renders these, which is what makes help unable to drift from behaviour; the
// Console made the same choice in internal/ui/keys.go and
// TestHelpCoversEveryBinding there asserts it. TestHelpMatchesResolution here
// asserts it for this table.
type Binding struct {
	// Keys are chord strings in [ParseChord] syntax. They are parsed when the
	// keymap is built, so a malformed chord in the table is a build-time
	// failure and not a key that silently never fires.
	Keys []string
	// Modes is where this binding is live.
	Modes ModeSet
	// Act is the intent.
	Act Action
	// Numeric fills [Resolution].Arg from the digit pressed. Used by the 1-9
	// pane jumps, so nine bindings are one row.
	Numeric bool
	// After is the mode transition; see [After].
	After After
	// Label overrides the generated key column in help ("1-9").
	Label string
	// Desc is the help text. Empty means "do not list": used for the prefix's
	// own send-literal binding, which is documented on the prefix row.
	Desc string
}

// DefaultPrefix is the one key hv claims in [ModePassthrough].
//
// It is ctrl+] (GS, 0x1d), and the choice is load-bearing:
//
//   - tmux's ctrl+b, screen's ctrl+a and zellij's ctrl+g are all taken. ctrl+g
//     is the worst of the three for hv specifically: it is Claude Code's
//     "edit in Vim" key, which the Phase 0 paste spike observed in the hint
//     line. Picking the prefix zellij picked would have broken the exact
//     workflow ADR-001's gate was written to protect.
//   - Every ctrl+letter is bound by readline, which every agent prompt
//     implements: ctrl+a/e/k/u/w/b/f/d/t/y are line editing, ctrl+c/g/d are
//     control, ctrl+l clears, ctrl+r is history, ctrl+v quotes.
//   - ctrl+] is not readline-bound, not in Claude Code's table, and is
//     reachable on every layout hv supports. Its historical user is telnet,
//     which is not running in an agent pane.
//
// A user who disagrees rebinds it: [Keymap.Prefix] is a field, and
// [Keymap.Conflicts] will tell them what their choice costs them.
const DefaultPrefix = "ctrl+]"

// DefaultBindings is the shipped keymap table.
//
// [ModePassthrough] is deliberately absent from every row. That is the whole
// design: in passthrough the only claimed key is the prefix, which
// [Keymap.Resolve] handles structurally rather than as a row, so no edit to
// this table can accidentally start charging the agent a key.
func DefaultBindings() []Binding {
	return []Binding{
		// Command mode: hv's keyboard.
		{Keys: []string{"?"}, Modes: InCommand, Act: ActHelp, Desc: "this help"},
		{Keys: []string{"|", "%"}, Modes: InCommand, Act: ActSplitRight, Desc: "split right"},
		{Keys: []string{"-", `"`}, Modes: InCommand, Act: ActSplitDown, Desc: "split down"},
		{Keys: []string{"x"}, Modes: InCommand, Act: ActClosePane, Desc: "close the focused pane"},
		{Keys: []string{"r"}, Modes: InCommand, Act: ActRestart, Desc: "restart an agent that exited"},
		{Keys: []string{"z"}, Modes: InCommand, Act: ActZoom, Desc: "zoom this pane on/off"},
		{Keys: []string{"h", "left"}, Modes: InCommand, Act: ActFocusLeft, Desc: "focus left"},
		{Keys: []string{"j", "down"}, Modes: InCommand, Act: ActFocusDown, Desc: "focus down"},
		{Keys: []string{"k", "up"}, Modes: InCommand, Act: ActFocusUp, Desc: "focus up"},
		{Keys: []string{"l", "right"}, Modes: InCommand, Act: ActFocusRight, Desc: "focus right"},
		{Keys: []string{"o", "tab"}, Modes: InCommand, Act: ActFocusNext, Desc: "focus the next pane"},
		{Keys: digitKeys(), Modes: InCommand, Act: ActFocusPane, Numeric: true,
			Label: "1-9", Desc: "focus that pane"},
		// Resize stays in command mode: it is the one hv action a user repeats,
		// and leaving after every nudge would mean nine prefixes to widen a
		// pane by nine columns.
		{Keys: []string{"ctrl+left"}, Modes: InCommand, Act: ActResizeLeft, After: AfterStay, Desc: "resize left (repeats)"},
		{Keys: []string{"ctrl+down"}, Modes: InCommand, Act: ActResizeDown, After: AfterStay, Desc: "resize down (repeats)"},
		{Keys: []string{"ctrl+up"}, Modes: InCommand, Act: ActResizeUp, After: AfterStay, Desc: "resize up (repeats)"},
		{Keys: []string{"ctrl+right"}, Modes: InCommand, Act: ActResizeRight, After: AfterStay, Desc: "resize right (repeats)"},
		{Keys: []string{"n"}, Modes: InCommand, Act: ActNextSession, Desc: "next agent"},
		{Keys: []string{"p"}, Modes: InCommand, Act: ActPrevSession, Desc: "previous agent"},
		{Keys: []string{"t"}, Modes: InCommand, Act: ActWorkspaces, Desc: "workspaces (switch, new, move)"},
		{Keys: []string{"w"}, Modes: InCommand, Act: ActConsole, Desc: "the agent list"},
		{Keys: []string{"g"}, Modes: InCommand, Act: ActGrid, Desc: "all agents on one screen, on/off"},
		{Keys: []string{"d"}, Modes: InCommand, Act: ActDetach, Desc: "same as w: the agent keeps running"},
		{Keys: []string{"["}, Modes: InCommand, Act: ActEnterCopy, After: AfterCopy, Desc: "scroll back through history, copy"},
		{Keys: []string{"]"}, Modes: InCommand, Act: ActPasteClipboard, Desc: "how to paste"},
		{Keys: []string{"esc", "q"}, Modes: InCommand, Act: ActCancel, After: AfterExit, Desc: "back to the pane"},

		// Copy mode: repetitive by nature, so bindings stay put by default.
		{Keys: []string{"k", "up"}, Modes: InCopy, Act: ActScrollUp, Desc: "up a line"},
		{Keys: []string{"j", "down"}, Modes: InCopy, Act: ActScrollDown, Desc: "down a line"},
		{Keys: []string{"pgup", "ctrl+b"}, Modes: InCopy, Act: ActScrollPageUp, Desc: "up a page"},
		{Keys: []string{"pgdown", "ctrl+f"}, Modes: InCopy, Act: ActScrollPageDown, Desc: "down a page"},
		{Keys: []string{"g", "home"}, Modes: InCopy, Act: ActScrollTop, Desc: "oldest line"},
		{Keys: []string{"G", "end"}, Modes: InCopy, Act: ActScrollBottom, Desc: "newest line"},
		{Keys: []string{"/"}, Modes: InCopy, Act: ActSearchForward, Desc: "search towards the newest line"},
		{Keys: []string{"?"}, Modes: InCopy, Act: ActSearchBackward, Desc: "search towards the oldest line"},
		{Keys: []string{"n"}, Modes: InCopy, Act: ActSearchNext, Desc: "next match, the way the search went"},
		{Keys: []string{"N"}, Modes: InCopy, Act: ActSearchPrev, Desc: "previous match"},
		{Keys: []string{"space", "v"}, Modes: InCopy, Act: ActSelectStart, Desc: "start selecting"},
		{Keys: []string{"y", "enter"}, Modes: InCopy, Act: ActCopySelection, After: AfterExit, Desc: "copy the selection and leave"},
		{Keys: []string{"esc", "q"}, Modes: InCopy, Act: ActCancel, After: AfterExit, Desc: "back to the pane"},
	}
}

// digitKeys is "1".."9": the pane jumps. Generated rather than written out so
// the table and [MaxPaneMark] cannot disagree.
func digitKeys() []string {
	out := make([]string, 0, MaxPaneMark)
	for d := 1; d <= MaxPaneMark; d++ {
		out = append(out, string(rune('0'+d)))
	}
	return out
}

// MaxPaneMark is the highest pane number reachable by a digit. Nine, because
// there is no digit ten and a two-key number would need a timeout.
const MaxPaneMark = 9

// Keymap resolves (mode, key) to an hv action or to "pass it to the pane".
//
// Build one with [NewKeymap] or [MustDefaultKeymap]; the zero value is not
// usable, because the chord strings in the table have not been parsed.
type Keymap struct {
	// Prefix is the one key claimed in [ModePassthrough].
	Prefix Chord
	// bindings is the parsed table, in declaration order: first match wins, so
	// order encodes precedence.
	bindings []parsedBinding
	// raw is the table as declared, kept for [Keymap.HelpRows] and
	// [Keymap.Bindings].
	raw []Binding
}

type parsedBinding struct {
	keys []Chord
	b    *Binding
}

// NewKeymap builds a keymap from a prefix chord string and a binding table.
//
// It fails rather than silently dropping a row: a malformed chord, a binding in
// a mode that does not exist, an empty key list, or two bindings claiming the
// same key in the same mode are all errors. The last of those is the "no silent
// shadowing" the roadmap's acceptance criterion asks for, enforced at build
// time instead of discovered when a key stops working.
func NewKeymap(prefix string, bindings []Binding) (*Keymap, error) {
	p, err := ParseChord(prefix)
	if err != nil {
		return nil, fmt.Errorf("input: prefix: %w", err)
	}
	km := &Keymap{Prefix: p, raw: make([]Binding, len(bindings))}
	copy(km.raw, bindings)

	seen := map[string]Action{}
	for i := range km.raw {
		b := &km.raw[i]
		if len(b.Keys) == 0 {
			return nil, fmt.Errorf("input: binding %q has no keys", b.Act)
		}
		if b.Modes == 0 {
			return nil, fmt.Errorf("input: binding %q is live in no mode", b.Act)
		}
		pb := parsedBinding{b: b}
		for _, k := range b.Keys {
			c, err := ParseChord(k)
			if err != nil {
				return nil, fmt.Errorf("input: binding %q: %w", b.Act, err)
			}
			pb.keys = append(pb.keys, c)
			for _, m := range b.Modes.Modes() {
				id := m.String() + " " + c.String()
				if prev, dup := seen[id]; dup {
					return nil, fmt.Errorf("input: %s in %s mode is claimed by both %q and %q",
						c, m, prev, b.Act)
				}
				seen[id] = b.Act
			}
		}
		km.bindings = append(km.bindings, pb)
	}
	return km, nil
}

// MustDefaultKeymap is the shipped keymap. It panics only if
// [DefaultBindings] is itself malformed, which is a compile-time-ish bug a test
// catches; there is no runtime path that can make it fail.
func MustDefaultKeymap() *Keymap {
	km, err := NewKeymap(DefaultPrefix, DefaultBindings())
	if err != nil {
		panic(err)
	}
	return km
}

// Bindings returns the declared table. The copy is defensive: a caller
// rendering help must not be able to mutate what Resolve walks.
func (k *Keymap) Bindings() []Binding {
	out := make([]Binding, len(k.raw))
	copy(out, k.raw)
	return out
}

// Resolution is what a key press means.
//
// Pass is the field callers must not ignore: when it is true the key belongs to
// the program in the pane, and the caller writes [EncodeKey]'s bytes to the
// PTY. Action is then [ActNone].
type Resolution struct {
	// Action is the hv intent, or [ActNone].
	Action Action
	// Arg carries the digit for [ActFocusPane], and is zero otherwise.
	Arg int
	// Next is the mode the pane is in after this key.
	Next Mode
	// Pass is true when the key goes to the program in the pane.
	Pass bool
	// Key is the chord as resolved, for logs and for "unknown key" messages.
	Key Chord
}

// Resolve maps one key press in one mode to a [Resolution].
//
// The three structural rules, which are not in the table because no edit to the
// table should be able to change them:
//
//  1. In a mode that passes unclaimed keys (passthrough), the prefix enters
//     command mode and EVERYTHING else is passed. Modifiers included: ctrl+c
//     reaches the agent, shift+tab reaches the agent, escape reaches the agent.
//  2. In command mode the prefix sends itself literally to the pane, so the
//     prefix key is not lost to the agent.
//  3. A key no binding claimed in a non-passing mode is swallowed, not passed.
//     Passing it would be worse: a stray key after the prefix would arrive at
//     the agent one keystroke late and out of context, which is how a "d" meant
//     for hv ends up in a prompt.
func (k *Keymap) Resolve(m Mode, c Chord) Resolution {
	if m.PassesUnclaimed() && c == k.Prefix {
		return Resolution{Action: ActEnterCommand, Next: ModeCommand, Key: c}
	}
	if m == ModeCommand && c == k.Prefix {
		return Resolution{Action: ActSendPrefix, Next: ModePassthrough, Pass: true, Key: c}
	}
	for _, pb := range k.bindings {
		if !pb.b.Modes.Has(m) {
			continue
		}
		for _, key := range pb.keys {
			if key != c {
				continue
			}
			r := Resolution{Action: pb.b.Act, Next: nextMode(m, pb.b.After), Key: c}
			if pb.b.Numeric && len(c.Name) == 1 && c.Name[0] >= '0' && c.Name[0] <= '9' {
				r.Arg = int(c.Name[0] - '0')
			}
			return r
		}
	}
	if m.PassesUnclaimed() {
		return Resolution{Next: m, Pass: true, Key: c}
	}
	// Unknown key in command mode: drop it and give the keyboard back. This is
	// the "one keystroke, then out" property that makes the prefix cheap.
	next := m
	if m == ModeCommand {
		next = ModePassthrough
	}
	return Resolution{Next: next, Key: c}
}

// ResolveKey is [Keymap.Resolve] for a [pane.KeyEvent], which is what a caller
// actually has. Releases resolve to a pass with no action, because the mode
// machine is driven by presses only and a swallowed release would desynchronise
// a program that tracks them.
func (k *Keymap) ResolveKey(m Mode, ev pane.KeyEvent) Resolution {
	if !ev.Press {
		return Resolution{Next: m, Pass: true, Key: ChordOf(ev)}
	}
	return k.Resolve(m, ChordOf(ev))
}

// HelpRow is one line of the help view.
type HelpRow struct {
	Mode Mode
	Keys string
	Desc string
}

// HelpRows generates the help view for a mode from the binding table.
//
// Every row here is a real binding because there is nowhere else for a row to
// come from; TestHelpMatchesResolution asserts the inverse, that every listed
// row resolves to the action it claims.
func (k *Keymap) HelpRows(m Mode) []HelpRow {
	out := make([]HelpRow, 0, len(k.raw)+1)
	if m.PassesUnclaimed() {
		out = append(out, HelpRow{
			Mode: m,
			Keys: k.Prefix.Pretty(),
			Desc: "hv's own keys; press it twice to send it to the pane. " +
				"Every other key goes straight to the pane.",
		})
		return out
	}
	for i := range k.raw {
		b := &k.raw[i]
		if !b.Modes.Has(m) || b.Desc == "" {
			continue
		}
		out = append(out, HelpRow{Mode: m, Keys: k.keyColumn(b), Desc: b.Desc})
	}
	return out
}

// keyColumn renders a binding's key list the way a user reads it.
func (k *Keymap) keyColumn(b *Binding) string {
	if b.Label != "" {
		return b.Label
	}
	parts := make([]string, 0, len(b.Keys))
	for _, s := range b.Keys {
		c, err := ParseChord(s)
		if err != nil {
			parts = append(parts, s)
			continue
		}
		parts = append(parts, c.Pretty())
	}
	return strings.Join(parts, " / ")
}

// HelpLines is [Keymap.HelpRows] laid out as plain aligned text, with no escape
// sequences: the view styles it. Same contract as the Console's helpLines.
func (k *Keymap) HelpLines(m Mode) []string {
	rows := k.HelpRows(m)
	w := 0
	for _, r := range rows {
		if n := len([]rune(r.Keys)); n > w {
			w = n
		}
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Keys+strings.Repeat(" ", w-len([]rune(r.Keys)))+"   "+r.Desc)
	}
	return out
}

// Actions lists every action the keymap can produce, sorted. Used by tests and
// by the config-schema work in Phase 5b, which must name actions a user can
// bind.
func (k *Keymap) Actions() []Action {
	seen := map[Action]bool{
		ActEnterCommand: true,
		ActSendPrefix:   true,
	}
	for i := range k.raw {
		seen[k.raw[i].Act] = true
	}
	out := make([]Action, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func nextMode(cur Mode, a After) Mode {
	switch a {
	case AfterStay:
		return cur
	case AfterExit:
		return ModePassthrough
	case AfterCopy:
		return ModeCopy
	}
	// AfterDefault: command mode is one keystroke deep; copy mode persists.
	if cur == ModeCommand {
		return ModePassthrough
	}
	return cur
}
