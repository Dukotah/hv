package input

import (
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// key builds a press from a chord string, which is how the tables below read
// like a keyboard rather than like a struct literal.
func key(t *testing.T, chord string) pane.KeyEvent {
	t.Helper()
	c, err := ParseChord(chord)
	if err != nil {
		t.Fatalf("ParseChord(%q): %v", chord, err)
	}
	return c.Event()
}

func TestParseChordNormalises(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want Chord
	}{
		{"a", Chord{Name: "a"}},
		{"A", Chord{Name: "A"}},
		// Shift on a bare letter folds into the letter: terminals send "A",
		// never "shift+a", and keeping both spellings is how a keymap binds one
		// while the agent receives the other.
		{"shift+a", Chord{Name: "A"}},
		{"Shift+A", Chord{Name: "A"}},
		// Shift survives when another modifier is present, because there the
		// terminal really does report it separately.
		{"ctrl+shift+a", Chord{Name: "a", Mods: pane.ModCtrl | pane.ModShift}},
		{"ctrl+b", Chord{Name: "b", Mods: pane.ModCtrl}},
		{"CTRL+B", Chord{Name: "b", Mods: pane.ModCtrl}},
		{"escape", Chord{Name: KeyEsc}},
		{"ESC", Chord{Name: KeyEsc}},
		{"return", Chord{Name: KeyEnter}},
		{"pagedown", Chord{Name: KeyPgDown}},
		{"pgdn", Chord{Name: KeyPgDown}},
		{"meta+x", Chord{Name: "x", Mods: pane.ModAlt}},
		{"alt+shift+tab", Chord{Name: KeyTab, Mods: pane.ModAlt | pane.ModShift}},
		{"shift+tab", Chord{Name: KeyTab, Mods: pane.ModShift}},
		// A trailing "+" is the plus key, not a dangling modifier.
		{"ctrl++", Chord{Name: "+", Mods: pane.ModCtrl}},
		{"+", Chord{Name: "+"}},
		{" ", Chord{Name: KeySpace}},
		{"ctrl+]", Chord{Name: "]", Mods: pane.ModCtrl}},
	}
	for _, c := range cases {
		got, err := ParseChord(c.in)
		if err != nil {
			t.Errorf("ParseChord(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseChord(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestParseChordRoundTrips(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"a", "A", "ctrl+b", "ctrl+alt+shift+f5", "esc", "ctrl+]", "alt+left", "super+k"} {
		c, err := ParseChord(s)
		if err != nil {
			t.Fatalf("ParseChord(%q): %v", s, err)
		}
		again, err := ParseChord(c.String())
		if err != nil {
			t.Fatalf("ParseChord(%q): %v", c.String(), err)
		}
		if again != c {
			t.Errorf("%q round-trip: %+v -> %q -> %+v", s, c, c.String(), again)
		}
	}
}

func TestParseChordRejects(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"", "ctrl+", "alt+"} {
		if _, err := ParseChord(s); err == nil {
			t.Errorf("ParseChord(%q) = nil error, want one", s)
		}
	}
}

func TestChordOfPrefersText(t *testing.T) {
	t.Parallel()
	// A non-US layout reports the US-layout Code and the real Text. Text wins,
	// or a German keyboard's "z" types a "y".
	got := ChordOf(pane.KeyEvent{Code: "y", Text: "z", Press: true})
	if want := (Chord{Name: "z"}); got != want {
		t.Errorf("ChordOf = %+v, want %+v", got, want)
	}
}

// TestEncodeKeyLegacy is the byte-level table. Every expected sequence cites
// where it comes from; an encoder nobody can check against a spec is an
// encoder that will be wrong in a way nobody notices.
func TestEncodeKeyLegacy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		chord string
		caps  Caps
		want  string
		src   string
	}{
		// C0 keys. ASCII / ECMA-48.
		{"enter", Caps{}, "\r", "ASCII CR: the Return key sends CR, not LF"},
		{"tab", Caps{}, "\t", "ASCII HT"},
		{"esc", Caps{}, "\x1b", "ASCII ESC"},
		{"space", Caps{}, " ", "ASCII SP"},
		{"backspace", Caps{}, "\x7f", "DEL: what every modern terminal sends for Backspace"},
		{"ctrl+backspace", Caps{}, "\x08", "BS: xterm's ctrl+Backspace"},
		{"ctrl+space", Caps{}, "\x00", "ASCII: ctrl clears bits 6-7, so ctrl+space is NUL"},

		// ctrl folding. ASCII.
		{"ctrl+a", Caps{}, "\x01", "ASCII: ctrl+A = SOH"},
		{"ctrl+c", Caps{}, "\x03", "ASCII: ctrl+C = ETX"},
		{"ctrl+g", Caps{}, "\x07", "ASCII: ctrl+G = BEL"},
		{"ctrl+z", Caps{}, "\x1a", "ASCII: ctrl+Z = SUB"},
		{"ctrl+]", Caps{}, "\x1d", "ASCII: ctrl+] = GS — hv's own prefix, sent literally on a double press"},
		{"ctrl+[", Caps{}, "\x1b", "ASCII: ctrl+[ = ESC"},
		{"ctrl+\\", Caps{}, "\x1c", "ASCII: ctrl+\\ = FS"},
		{"ctrl+?", Caps{}, "\x7f", "ASCII: ctrl+? = DEL"},

		// shift+tab. xterm ctlseqs: Shift-Tab -> CSI Z (CBT).
		{"shift+tab", Caps{}, "\x1b[Z", "xterm ctlseqs: CSI Z, cursor backward tabulation"},

		// alt is an ESC prefix. xterm's metaSendsEscape, the default.
		{"alt+a", Caps{}, "\x1ba", "xterm metaSendsEscape"},
		{"alt+enter", Caps{}, "\x1b\r", "xterm metaSendsEscape applied to CR"},
		{"alt+backspace", Caps{}, "\x1b\x7f", "xterm metaSendsEscape applied to DEL"},
		{"ctrl+alt+a", Caps{}, "\x1b\x01", "ESC prefix over the ctrl-folded byte"},

		// Printable text passes through, including non-ASCII.
		{"a", Caps{}, "a", "the character itself"},
		{"A", Caps{}, "A", "the character itself"},
		{"é", Caps{}, "é", "UTF-8 of the character itself"},

		// Cursor keys. xterm ctlseqs, "Cursor Keys".
		{"up", Caps{}, "\x1b[A", "xterm ctlseqs: CSI A in normal cursor mode"},
		{"down", Caps{}, "\x1b[B", "xterm ctlseqs: CSI B"},
		{"right", Caps{}, "\x1b[C", "xterm ctlseqs: CSI C"},
		{"left", Caps{}, "\x1b[D", "xterm ctlseqs: CSI D"},
		{"up", Caps{CursorKeyApp: true}, "\x1bOA", "xterm ctlseqs: SS3 A under DECCKM"},
		{"left", Caps{CursorKeyApp: true}, "\x1bOD", "xterm ctlseqs: SS3 D under DECCKM"},
		// A MODIFIED cursor key is CSI 1 ; mods <final> in both modes.
		{"shift+up", Caps{}, "\x1b[1;2A", "xterm ctlseqs: mods param = 1+shift(1)"},
		{"alt+up", Caps{}, "\x1b[1;3A", "1+alt(2)"},
		{"ctrl+up", Caps{}, "\x1b[1;5A", "1+ctrl(4)"},
		{"ctrl+shift+up", Caps{}, "\x1b[1;6A", "1+shift(1)+ctrl(4)"},
		{"ctrl+alt+shift+up", Caps{}, "\x1b[1;8A", "1+shift(1)+alt(2)+ctrl(4)"},
		{"ctrl+up", Caps{CursorKeyApp: true}, "\x1b[1;5A", "modified cursor keys stay CSI even under DECCKM"},
		{"super+up", Caps{}, "\x1b[1;9A", "1+meta(8); hv maps ModSuper onto xterm's meta bit"},

		// home/end. xterm's PC-style H/F.
		{"home", Caps{}, "\x1b[H", "xterm ctlseqs: CSI H"},
		{"end", Caps{}, "\x1b[F", "xterm ctlseqs: CSI F"},
		{"ctrl+home", Caps{}, "\x1b[1;5H", "CSI 1 ; 5 H"},

		// Editing keys. xterm ctlseqs, CSI <n> ~.
		{"insert", Caps{}, "\x1b[2~", "xterm ctlseqs: CSI 2 ~"},
		{"delete", Caps{}, "\x1b[3~", "xterm ctlseqs: CSI 3 ~"},
		{"pgup", Caps{}, "\x1b[5~", "xterm ctlseqs: CSI 5 ~"},
		{"pgdown", Caps{}, "\x1b[6~", "xterm ctlseqs: CSI 6 ~"},
		{"shift+delete", Caps{}, "\x1b[3;2~", "CSI 3 ; 2 ~"},

		// Function keys. xterm ctlseqs, "PC-Style Function Keys".
		{"f1", Caps{}, "\x1bOP", "SS3 P"},
		{"f2", Caps{}, "\x1bOQ", "SS3 Q"},
		{"f3", Caps{}, "\x1bOR", "SS3 R"},
		{"f4", Caps{}, "\x1bOS", "SS3 S"},
		{"shift+f1", Caps{}, "\x1b[1;2P", "CSI 1 ; 2 P"},
		{"f5", Caps{}, "\x1b[15~", "CSI 15 ~"},
		{"f6", Caps{}, "\x1b[17~", "CSI 17 ~ — 16 is skipped, a real gap in the numbering"},
		{"f10", Caps{}, "\x1b[21~", "CSI 21 ~"},
		{"f11", Caps{}, "\x1b[23~", "CSI 23 ~ — 22 skipped"},
		{"f12", Caps{}, "\x1b[24~", "CSI 24 ~"},
		{"f20", Caps{}, "\x1b[34~", "CSI 34 ~"},
		{"ctrl+f5", Caps{}, "\x1b[15;5~", "CSI 15 ; 5 ~"},
	}
	for _, c := range cases {
		got := string(EncodeKey(key(t, c.chord), c.caps))
		if got != c.want {
			t.Errorf("EncodeKey(%s, %+v) = %q, want %q (%s)", c.chord, c.caps, got, c.want, c.src)
		}
	}
}

func TestEncodeKeyEnhancedOnlyWhenAdvertised(t *testing.T) {
	t.Parallel()
	// ctrl+shift+a has no legacy encoding. Without an advertised protocol hv
	// emits NOTHING rather than inventing bytes: a wrong keystroke delivered to
	// an agent is worse than a dropped one.
	if got := EncodeKey(key(t, "ctrl+shift+a"), Caps{}); got != nil {
		t.Errorf("ctrl+shift+a with no caps = %q, want nil", got)
	}
	cases := []struct {
		chord string
		caps  Caps
		want  string
		src   string
	}{
		{"ctrl+shift+a", Caps{ModifyOtherKeys: 2}, "\x1b[27;6;97~",
			"xterm ctlseqs modifyOtherKeys: CSI 27 ; mods ; code ~, code 97 = 'a'"},
		{"ctrl+shift+a", Caps{Kitty: true}, "\x1b[97;6u",
			"Kitty keyboard protocol: CSI unicode-key-code ; modifiers u"},
		// Kitty wins when both are advertised: a program that asked for the
		// richer protocol asked for it.
		{"ctrl+shift+a", Caps{Kitty: true, ModifyOtherKeys: 2}, "\x1b[97;6u",
			"Kitty takes precedence"},
		{"ctrl+enter", Caps{ModifyOtherKeys: 2}, "\x1b[27;5;13~",
			"code 13 = CR, the legacy code point Enter reports"},
		{"ctrl+enter", Caps{Kitty: true}, "\x1b[13;5u", "Kitty uses the same legacy code point"},
		{"ctrl+tab", Caps{Kitty: true}, "\x1b[9;5u", "code 9 = HT"},
		{"ctrl+1", Caps{ModifyOtherKeys: 2}, "\x1b[27;5;49~", "code 49 = '1'; ctrl+1 has no C0"},
	}
	for _, c := range cases {
		got := string(EncodeKey(key(t, c.chord), c.caps))
		if got != c.want {
			t.Errorf("EncodeKey(%s, %+v) = %q, want %q (%s)", c.chord, c.caps, got, c.want, c.src)
		}
	}
	// Without an enhanced protocol these fall back to the unmodified byte,
	// which is what xterm itself does.
	for _, c := range []struct{ chord, want string }{
		{"ctrl+enter", "\r"},
		{"ctrl+tab", "\t"},
		{"ctrl+esc", "\x1b"},
	} {
		if got := string(EncodeKey(key(t, c.chord), Caps{})); got != c.want {
			t.Errorf("EncodeKey(%s, legacy) = %q, want %q", c.chord, got, c.want)
		}
	}
}

func TestEncodeKeyDropsReleasesAndUnknowns(t *testing.T) {
	t.Parallel()
	down := key(t, "a")
	down.Press = false
	if got := EncodeKey(down, Caps{}); got != nil {
		t.Errorf("release encoded to %q, want nil", got)
	}
	// pane.KeyEvent documents that unknown keys are dropped silently rather
	// than surfaced as an error that loses the rest of the user's input.
	if got := EncodeKey(pane.KeyEvent{Code: "kp_begin", Press: true}, Caps{}); got != nil {
		t.Errorf("unknown key encoded to %q, want nil", got)
	}
	if got := EncodeKey(pane.KeyEvent{Press: true}, Caps{}); got != nil {
		t.Errorf("empty key encoded to %q, want nil", got)
	}
}

func TestEncodeTextNormalisesNewlinesToCR(t *testing.T) {
	t.Parallel()
	// EncodeText is typing, not pasting: a newline here IS a submit, and the
	// byte a terminal sends for Return is CR. Anything multi-line and
	// user-supplied must go through EncodePaste instead.
	if got := string(EncodeText("a\r\nb\nc")); got != "a\rb\rc" {
		t.Errorf("EncodeText = %q, want %q", got, "a\rb\rc")
	}
}

// TestEncodeKeyNeverPanics fuzzes the shape rather than the bytes: the encoder
// is on the path of every keystroke, so a panic here is a multiplexer that
// dies when someone presses a key.
func TestEncodeKeyNeverPanics(t *testing.T) {
	t.Parallel()
	names := []string{"", "a", "Z", "é", "enter", "f99", "kp0", "up", "space", "\x00", "ctrl", "   "}
	for _, n := range names {
		for mods := pane.Mods(0); mods <= 15; mods++ {
			for _, caps := range []Caps{{}, {Kitty: true}, {ModifyOtherKeys: 2}, {CursorKeyApp: true}} {
				_ = EncodeKey(pane.KeyEvent{Code: n, Mods: mods, Press: true}, caps)
				_ = EncodeKey(pane.KeyEvent{Text: n, Mods: mods, Press: true}, caps)
			}
		}
	}
}
