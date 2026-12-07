// Package input is hv's key, mouse, paste and clipboard mapping layer.
//
// It is Phase 2d. It is pure: no terminal, no PTY, no syscall, no goroutine, no
// package-level mutable state. Everything here is (value in) -> (bytes or
// decision out), which is what makes the paste gate and the key tables testable
// as assertions rather than as opinions.
//
// # The constraint that defines this package
//
// Every key hv claims is a key the agent inside the pane cannot see. tmux feels
// hostile inside a coding-agent TUI for exactly that reason: ctrl+b is gone,
// and so is whatever else the config reserved. docs/ROADMAP.md commits hv to the
// opposite default:
//
//	an agent pane gets FULL PASSTHROUGH, and hv's own bindings live behind one
//	explicit chord.
//
// So [ModePassthrough] binds exactly ONE key — [Keymap.Prefix] — and resolves
// every other key to "give it to the pane". hv's bindings live in
// [ModeCommand], which only the prefix can enter. [Keymap.Conflicts] is the
// enforcement: it reports any binding that would shadow a key an agent needs,
// and TestDefaultKeymapShadowsNoAgentKeys asserts the shipped default shadows
// none of Claude Code's.
//
// # What lives where
//
//   - chord.go   — [Chord]: the canonical name set for [pane.KeyEvent].Code,
//     which Phase 2a deliberately left to this lane.
//   - keyenc.go  — [EncodeKey]: a key event to the bytes a terminal app expects.
//     This is the file Phase 3's respond/queue imports instead of hand-rolling a
//     second encoder (ROADMAP 2d risk 1).
//   - keymap.go  — the one declarative binding table, its resolver, and the help
//     view generated from it.
//   - conflict.go— shadow detection against an agent's reserved keys.
//   - paste.go   — bracketed paste. THE GATE.
//   - mouse.go   — SGR 1006 encode/decode.
//   - osc52.go   — clipboard set/query, capped.
package input

import (
	"fmt"
	"strings"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// Canonical key names.
//
// [pane.KeyEvent] documents Code as "a stable lowercase ASCII name" and leaves
// the name set to this lane, because this lane owns the keymap table and fixing
// the names in package pane would have forced a translation layer. This is that
// name set. It is the bubbletea/crossterm spelling where they agree, because the
// Console's table in internal/hv/ui/keys.go already uses it and two spellings of
// "pgdown" in one program is a bug waiting to be filed.
const (
	KeyEnter     = "enter"
	KeyTab       = "tab"
	KeyBackspace = "backspace"
	KeyEsc       = "esc"
	KeySpace     = "space"
	KeyUp        = "up"
	KeyDown      = "down"
	KeyRight     = "right"
	KeyLeft      = "left"
	KeyHome      = "home"
	KeyEnd       = "end"
	KeyInsert    = "insert"
	KeyDelete    = "delete"
	KeyPgUp      = "pgup"
	KeyPgDown    = "pgdown"
)

// keyAliases maps the spellings other code and other people use onto the
// canonical names above. Accepting aliases on the way in and emitting only
// canonical names on the way out is what keeps a config file ("escape") and the
// Console's table ("esc") from being two different keys.
var keyAliases = map[string]string{
	"escape":   KeyEsc,
	"return":   KeyEnter,
	"ret":      KeyEnter,
	"cr":       KeyEnter,
	"bs":       KeyBackspace,
	"del":      KeyDelete,
	"ins":      KeyInsert,
	"pageup":   KeyPgUp,
	"pgup":     KeyPgUp,
	"prior":    KeyPgUp,
	"pagedown": KeyPgDown,
	"pgdn":     KeyPgDown,
	"next":     KeyPgDown,
	"spc":      KeySpace,
	" ":        KeySpace,
}

// modAliases maps modifier spellings onto bits. "meta" is alt: on every
// terminal hv can reach, the Meta key is delivered as an ESC prefix, which is
// alt's encoding (see keyenc.go).
var modAliases = map[string]pane.Mods{
	"ctrl":    pane.ModCtrl,
	"control": pane.ModCtrl,
	"c":       pane.ModCtrl,
	"alt":     pane.ModAlt,
	"meta":    pane.ModAlt,
	"opt":     pane.ModAlt,
	"option":  pane.ModAlt,
	"m":       pane.ModAlt,
	"shift":   pane.ModShift,
	"s":       pane.ModShift,
	"super":   pane.ModSuper,
	"cmd":     pane.ModSuper,
	"win":     pane.ModSuper,
}

// Chord is one canonical key press: a name plus modifiers.
//
// Name is either a canonical named key (the Key* constants, or "f1".."f20") or
// a single printable character ("a", "A", "/", "é"). It is the keymap's lookup
// key and the help view's label, so it has exactly one spelling per key; see
// [ParseChord] for the normalisation rules.
type Chord struct {
	Name string
	Mods pane.Mods
}

// ParseChord parses a chord string such as "ctrl+b", "shift+tab", "esc", "A"
// or "ctrl+alt+/".
//
// Normalisation, which is the whole reason this function exists:
//
//   - Modifier and multi-character key names are case-folded, so "Ctrl+Esc"
//     and "ctrl+ESC" are one chord.
//   - A single-character name keeps its case, because case IS the character:
//     "A" and "a" are different keys to a terminal app.
//   - Shift on a bare letter is folded into the letter ("shift+a" -> "A").
//     Terminals do not send "shift+a"; they send "A". Keeping both spellings
//     would let a keymap bind one and an agent receive the other, which is
//     precisely the silent-shadowing bug this package exists to prevent.
//     Shift is kept when another modifier is present ("ctrl+shift+a"), because
//     there the terminal really does report shift separately.
//   - A trailing "+" is the plus key: "ctrl++" is ctrl and '+'.
func ParseChord(s string) (Chord, error) {
	if s == "" {
		return Chord{}, fmt.Errorf("input: empty chord")
	}
	var mods pane.Mods
	rest := s
	for {
		i := strings.Index(rest, "+")
		// No "+" left, or a leading one (the plus key itself): the remainder is
		// the key.
		if i <= 0 {
			break
		}
		m, ok := modAliases[strings.ToLower(rest[:i])]
		if !ok {
			break
		}
		if i == len(rest)-1 {
			// "ctrl+": a modifier with nothing after it. The plus key is
			// "ctrl++", which takes the i <= 0 branch on the next pass.
			return Chord{}, fmt.Errorf("input: chord %q has modifiers but no key", s)
		}
		mods |= m
		rest = rest[i+1:]
	}
	if rest == "" {
		return Chord{}, fmt.Errorf("input: chord %q has modifiers but no key", s)
	}
	return newChord(rest, mods), nil
}

// MustParseChord is [ParseChord] for constant chords in tables. It panics on a
// malformed chord, which is a programming error in a literal, not input.
func MustParseChord(s string) Chord {
	c, err := ParseChord(s)
	if err != nil {
		panic(err)
	}
	return c
}

// newChord applies the normalisation rules documented on [ParseChord].
func newChord(name string, mods pane.Mods) Chord {
	if n := len([]rune(name)); n > 1 {
		name = strings.ToLower(name)
		if alias, ok := keyAliases[name]; ok {
			name = alias
		}
	} else if alias, ok := keyAliases[name]; ok {
		// The one single-character alias: " " is the space key.
		name = alias
	}
	if isSingleLetter(name) {
		switch {
		case mods&^pane.ModShift == 0 && mods&pane.ModShift != 0:
			// shift+a -> A. Terminals send "A", never "shift+a".
			name = strings.ToUpper(name)
			mods &^= pane.ModShift
		case mods&(pane.ModCtrl|pane.ModAlt|pane.ModSuper) != 0:
			// ctrl+B and ctrl+b are the same key and the same byte (ASCII ctrl
			// clears bits 6-7 either way), and shift is reported separately, so
			// the letter is lower-cased to one spelling.
			name = strings.ToLower(name)
		}
	}
	return Chord{Name: name, Mods: mods}
}

func isSingleLetter(s string) bool {
	if len(s) != 1 {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// ChordOf derives the chord for a key event. [pane.KeyEvent] carries either a
// Code (a named key) or Text (the literal character the key produced); Text
// wins when both are set, because Text is what the user's layout actually
// produced and Code may be the unshifted US-layout name of the same key.
func ChordOf(k pane.KeyEvent) Chord {
	name := k.Code
	if k.Text != "" {
		name = k.Text
	}
	return newChord(name, k.Mods)
}

// Event turns a chord back into a key event, so a keymap row can be fed to
// [EncodeKey] (which is how "send the prefix literally to the pane" works).
func (c Chord) Event() pane.KeyEvent {
	k := pane.KeyEvent{Mods: c.Mods, Press: true}
	// Text is only for a key that actually produces text. ctrl+g produces BEL,
	// not a "g", so it travels as a Code — otherwise a backend that writes
	// KeyEvent.Text straight through would type a letter where the agent
	// expected a control byte.
	if isPrintableName(c.Name) && c.Mods&(pane.ModCtrl|pane.ModAlt|pane.ModSuper) == 0 {
		k.Text = c.Name
		return k
	}
	k.Code = c.Name
	return k
}

// isPrintableName reports whether a chord name is a literal character rather
// than one of the named keys.
func isPrintableName(s string) bool {
	r := []rune(s)
	if len(r) != 1 {
		return false
	}
	return r[0] >= 0x20 && r[0] != 0x7f
}

// modOrder is the order modifiers appear in [Chord.String]. Fixed, so a chord
// has one printed form and help output is stable.
var modOrder = []struct {
	bit  pane.Mods
	name string
}{
	{pane.ModCtrl, "ctrl"},
	{pane.ModAlt, "alt"},
	{pane.ModShift, "shift"},
	{pane.ModSuper, "super"},
}

// String renders the chord in the form [ParseChord] accepts, which makes
// round-tripping a config file lossless.
func (c Chord) String() string {
	if c.Name == "" {
		return ""
	}
	var b strings.Builder
	for _, m := range modOrder {
		if c.Mods&m.bit != 0 {
			b.WriteString(m.name)
			b.WriteByte('+')
		}
	}
	b.WriteString(c.Name)
	return b.String()
}

// Pretty renders the chord for a human: arrows as glyphs, the rest as typed.
// The Console's keys.go does the same thing for the same reason.
func (c Chord) Pretty() string {
	s := c.String()
	switch c.Name {
	case KeyUp:
		return strings.TrimSuffix(s, KeyUp) + "↑"
	case KeyDown:
		return strings.TrimSuffix(s, KeyDown) + "↓"
	case KeyLeft:
		return strings.TrimSuffix(s, KeyLeft) + "←"
	case KeyRight:
		return strings.TrimSuffix(s, KeyRight) + "→"
	}
	return s
}
