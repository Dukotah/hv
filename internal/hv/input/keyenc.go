package input

import (
	"strconv"
	"strings"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// Caps is what the pane's backend advertises about the program running in it.
//
// Every field here changes the bytes a key produces, and every one of them is
// a mode the PROGRAM sets, not a preference hv has. The backend is the only
// thing that knows (it parsed the DECSET), so [EncodeKey] takes the caps rather
// than guessing. The zero value is the conservative, universally understood
// encoding: ANSI cursor keys, no modifyOtherKeys, no Kitty protocol.
//
// A caller that passes caps the program did not actually enable does not get a
// rendering glitch, it gets the wrong keystroke delivered to an agent — so the
// rule is: default to the zero value, and only widen from what the backend
// reports.
type Caps struct {
	// CursorKeyApp is DECCKM (CSI ?1h): arrows and home/end are sent as SS3
	// (ESC O A) instead of CSI (ESC [ A). Full-screen apps set it; the shell
	// does not.
	CursorKeyApp bool

	// BracketedPaste is DECSET 2004. See [EncodePaste]; it is in Caps so that
	// one struct describes the whole input contract of a pane.
	BracketedPaste bool

	// ModifyOtherKeys is xterm's modifyOtherKeys level: 0 off, 1 or 2 on. At
	// level >= 1 combinations that have no legacy encoding (ctrl+shift+a,
	// ctrl+enter, ctrl+tab) are sent as CSI 27 ; mods ; code ~ instead of being
	// flattened onto the unmodified key.
	ModifyOtherKeys int

	// Kitty is the Kitty keyboard protocol (CSI > 1 u / progressive
	// enhancement). When set it takes precedence over ModifyOtherKeys for the
	// same otherwise-unencodable combinations, because a program that asked for
	// Kitty asked for the richer form.
	Kitty bool
}

// modParam is the xterm modifier parameter: 1 + a bitmask.
//
// Source: xterm ctlseqs, "PC-Style Function Keys" — the modifier encoding is
// shift=1, alt=2, ctrl=4, meta=8, and the parameter sent is that sum plus one,
// so an unmodified key has parameter 1. hv maps ModSuper onto the 8 bit because
// that is the bit xterm labels meta and the only one a terminal will forward.
func modParam(m pane.Mods) int {
	p := 1
	if m&pane.ModShift != 0 {
		p += 1
	}
	if m&pane.ModAlt != 0 {
		p += 2
	}
	if m&pane.ModCtrl != 0 {
		p += 4
	}
	if m&pane.ModSuper != 0 {
		p += 8
	}
	return p
}

// csiFinal is the named keys encoded as CSI/SS3 plus a final letter.
//
// Source: xterm ctlseqs, "Cursor Keys" (A/B/C/D) and "Editing Keys" (H/F for
// home/end in xterm's PC mode; the vt220 ESC [ 1 ~ / ESC [ 4 ~ spelling is the
// "VT220-style" alternative, and xterm's own default — which is what Claude
// Code's and every agent TUI's readline sees — is H/F).
var csiFinal = map[string]byte{
	KeyUp:    'A',
	KeyDown:  'B',
	KeyRight: 'C',
	KeyLeft:  'D',
	KeyHome:  'H',
	KeyEnd:   'F',
}

// ss3Final is the keys that use SS3 (ESC O x) when unmodified and CSI 1 ; m x
// when modified: F1-F4 always, cursor/editing keys only in application mode.
//
// Source: xterm ctlseqs, "PC-Style Function Keys": F1-F4 are SS3 P/Q/R/S.
var ss3Final = map[string]byte{
	"f1": 'P',
	"f2": 'Q',
	"f3": 'R',
	"f4": 'S',
}

// tildeNum is the keys encoded as CSI <number> ~.
//
// Source: xterm ctlseqs, "PC-Style Function Keys" and "Editing Keys". The gaps
// in the function-key numbering (no 16, 22, 27, 30, 35) are real: those codes
// were vt220 keys that never existed on a PC keyboard.
var tildeNum = map[string]int{
	KeyInsert: 2,
	KeyDelete: 3,
	KeyPgUp:   5,
	KeyPgDown: 6,
	"f5":      15,
	"f6":      17,
	"f7":      18,
	"f8":      19,
	"f9":      20,
	"f10":     21,
	"f11":     23,
	"f12":     24,
	"f13":     25,
	"f14":     26,
	"f15":     28,
	"f16":     29,
	"f17":     31,
	"f18":     32,
	"f19":     33,
	"f20":     34,
}

// EncodeKey turns a key press into the bytes a terminal application expects.
//
// This is the one key encoder in hv. The roadmap calls for it explicitly
// (Phase 2d risk 1): Phase 3's respond/queue needs exactly this function to
// type into a pane, and a second hand-rolled encoder would be a second set of
// bugs. Phase 3 imports this; it does not copy it.
//
// Releases encode to nil: none of the legacy encodings can express a release,
// and hv does not advertise the Kitty event-types flag that could. A caller
// MUST treat nil as "nothing to write", not as an error.
//
// Unknown key names also encode to nil, deliberately silently: [pane.KeyEvent]
// documents that unknown keys are dropped rather than surfaced as an error that
// loses the rest of the user's input.
func EncodeKey(k pane.KeyEvent, caps Caps) []byte {
	if !k.Press {
		return nil
	}
	c := ChordOf(k)
	if c.Name == "" {
		return nil
	}

	// 1. Named keys with a CSI/SS3 encoding. These carry their modifiers in the
	//    sequence itself, so they never need modifyOtherKeys.
	if b := encodeNamed(c, caps); b != nil {
		return b
	}

	// 2. C0 keys (enter, tab, backspace, esc, space) and printable characters.
	//    These are where modifiers run out of room, and where the enhanced
	//    protocols earn their keep.
	if b := encodeC0OrText(c, caps); b != nil {
		return b
	}

	// 3. No legacy encoding exists for this combination. Only an enhanced
	//    protocol can carry it, and only if the program asked for one.
	return encodeEnhanced(c, caps)
}

// encodeNamed handles arrows, home/end, the CSI-tilde editing/function keys and
// F1-F4.
func encodeNamed(c Chord, caps Caps) []byte {
	m := modParam(c.Mods)

	if fin, ok := csiFinal[c.Name]; ok {
		if m != 1 {
			// Source: xterm ctlseqs — a modified cursor key is always CSI
			// 1 ; mods <final>, in BOTH normal and application cursor mode.
			return []byte("\x1b[1;" + strconv.Itoa(m) + string(fin))
		}
		if caps.CursorKeyApp {
			return []byte{0x1b, 'O', fin}
		}
		return []byte{0x1b, '[', fin}
	}
	if fin, ok := ss3Final[c.Name]; ok {
		if m != 1 {
			return []byte("\x1b[1;" + strconv.Itoa(m) + string(fin))
		}
		return []byte{0x1b, 'O', fin}
	}
	if n, ok := tildeNum[c.Name]; ok {
		if m != 1 {
			return []byte("\x1b[" + strconv.Itoa(n) + ";" + strconv.Itoa(m) + "~")
		}
		return []byte("\x1b[" + strconv.Itoa(n) + "~")
	}
	return nil
}

// c0Base is the unmodified byte for the keys that map to a C0 control.
//
// Source: ECMA-48 / ASCII. enter is CR (0x0d), not LF: a terminal's Return key
// sends CR and the line discipline (or the application) decides what that
// means. backspace is DEL (0x7f), which is what every modern terminal sends for
// the Backspace key — BS (0x08) is what ctrl+backspace sends.
var c0Base = map[string]byte{
	KeyEnter:     '\r',
	KeyTab:       '\t',
	KeyEsc:       0x1b,
	KeyBackspace: 0x7f,
	KeySpace:     ' ',
}

// encodeC0OrText handles the C0 keys and literal characters, including the
// ctrl-folding and alt-as-ESC-prefix rules.
func encodeC0OrText(c Chord, caps Caps) []byte {
	// shift+tab is CBT (cursor backward tabulation). Source: xterm ctlseqs,
	// "Shift-Tab" -> CSI Z. It is listed here rather than in the named table
	// because unmodified tab is a C0 byte.
	if c.Name == KeyTab && c.Mods == pane.ModShift {
		return []byte("\x1b[Z")
	}

	base, isC0 := c0Base[c.Name]
	printable := isPrintableName(c.Name)
	if !isC0 && !printable {
		return nil
	}

	mods := c.Mods
	alt := mods&pane.ModAlt != 0
	mods &^= pane.ModAlt

	var body []byte
	switch {
	case mods == 0:
		if isC0 {
			body = []byte{base}
		} else {
			body = []byte(c.Name)
		}

	case mods == pane.ModCtrl:
		// ctrl folds a printable character onto its C0 control. Source: ASCII
		// — ctrl clears bits 6 and 7, so ctrl+A..ctrl+Z are 0x01..0x1a,
		// ctrl+space / ctrl+@ is NUL, and ctrl+[ \ ] ^ _ are 0x1b..0x1f.
		if isC0 {
			switch c.Name {
			case KeySpace:
				body = []byte{0x00}
			case KeyBackspace:
				// ctrl+backspace is BS. Source: xterm's backarrowKey /
				// ctrlBackarrowKey pairing — the two bytes DEL and BS are the
				// Backspace key with and without ctrl.
				body = []byte{0x08}
			case KeyEsc, KeyEnter, KeyTab:
				// ctrl+esc, ctrl+enter and ctrl+tab have no legacy encoding;
				// xterm flattens them onto the unmodified byte. Let the
				// enhanced path have them first if the program asked for one.
				if b := encodeEnhanced(c, caps); b != nil {
					return b
				}
				body = []byte{base}
			default:
				body = []byte{base}
			}
			break
		}
		r := []rune(c.Name)[0]
		switch {
		case r >= 'a' && r <= 'z':
			body = []byte{byte(r - 'a' + 1)}
		case r >= 'A' && r <= 'Z':
			body = []byte{byte(r - 'A' + 1)}
		case r == '@':
			body = []byte{0x00}
		case r >= '[' && r <= '_':
			body = []byte{byte(r - '@')}
		case r == '?':
			body = []byte{0x7f}
		default:
			// ctrl+1, ctrl+; and friends: no C0 exists. Enhanced or nothing.
			return encodeEnhanced(c, caps)
		}

	default:
		// Anything still holding shift or super after alt was peeled off has no
		// legacy form.
		return encodeEnhanced(c, caps)
	}

	if alt {
		// alt is an ESC prefix. Source: xterm's metaSendsEscape, which is the
		// default and the only behaviour agent TUIs are written against; the
		// alternative (setting bit 8) is 8-bit-clean-hostile and long dead.
		return append([]byte{0x1b}, body...)
	}
	return body
}

// encodeEnhanced emits CSI u (Kitty) or CSI 27 ; mods ; code ~
// (modifyOtherKeys) for a combination the legacy encodings cannot express.
// It returns nil when the program advertised neither, which is the honest
// answer: the keystroke is not representable and hv will not invent bytes for
// it.
func encodeEnhanced(c Chord, caps Caps) []byte {
	code, ok := enhancedCode(c.Name)
	if !ok {
		return nil
	}
	m := modParam(c.Mods)
	switch {
	case caps.Kitty:
		// Source: Kitty keyboard protocol, "Encoding of key events":
		// CSI unicode-key-code ; modifiers u, with the same 1+bitmask
		// modifier parameter as xterm.
		return []byte("\x1b[" + strconv.Itoa(code) + ";" + strconv.Itoa(m) + "u")
	case caps.ModifyOtherKeys >= 1:
		// Source: xterm ctlseqs, "Alt and Meta Keys" / modifyOtherKeys:
		// CSI 27 ; modifier ; character ~
		return []byte("\x1b[27;" + strconv.Itoa(m) + ";" + strconv.Itoa(code) + "~")
	}
	return nil
}

// enhancedCode is the Unicode code point an enhanced protocol reports for a
// key. Named keys use their C0/legacy code point, which is what both protocols
// specify (Kitty: "the unicode code point of the key ... for keys like Enter
// the legacy control code").
func enhancedCode(name string) (int, bool) {
	if b, ok := c0Base[name]; ok {
		if name == KeySpace {
			return 32, true
		}
		return int(b), true
	}
	r := []rune(name)
	if len(r) == 1 {
		return int(r[0]), true
	}
	return 0, false
}

// EncodeText encodes literal text for a program that is NOT in a paste: each
// rune as itself, with newlines normalised to CR.
//
// This is what Phase 3's respond uses for a short answer typed into a prompt;
// anything multi-line or user-supplied goes through [EncodePaste] instead,
// because a bare newline here is a submit.
func EncodeText(s string) []byte {
	s = strings.ReplaceAll(s, "\r\n", "\r")
	s = strings.ReplaceAll(s, "\n", "\r")
	return []byte(s)
}
