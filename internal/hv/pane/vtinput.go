package pane

import (
	uv "github.com/charmbracelet/ultraviolet"
)

// This file is the whole of hv's key and mouse translation for the x/vt
// backend: a [KeyEvent] or [MouseEvent] in, an x/vt event out.
//
// It is NOT an encoder. pane.go is explicit that hv must not turn keys into
// bytes, and it does not: x/vt's SendKey does the encoding, because only the
// emulator knows whether the program asked for application cursor keys or an
// application keypad. All that happens here is naming.
//
// Phase 2d owns [KeyEvent].Code's name set, because 2d owns the keymap table.
// Until it lands, hv still has to be able to type into a pane (Phase 3's
// respond/queue need exactly this), so this table is the interim answer and is
// deliberately one table in one file: when 2d defines the real names, it
// replaces keyCodes and nothing else moves.

// keyCodes maps [KeyEvent].Code — "a stable lowercase ASCII name", per pane.go —
// onto x/vt's key runes.
var keyCodes = map[string]rune{
	"enter":     uv.KeyEnter,
	"return":    uv.KeyEnter,
	"tab":       uv.KeyTab,
	"escape":    uv.KeyEscape,
	"esc":       uv.KeyEscape,
	"backspace": uv.KeyBackspace,
	"delete":    uv.KeyDelete,
	"insert":    uv.KeyInsert,
	"space":     uv.KeySpace,
	"up":        uv.KeyUp,
	"down":      uv.KeyDown,
	"left":      uv.KeyLeft,
	"right":     uv.KeyRight,
	"home":      uv.KeyHome,
	"end":       uv.KeyEnd,
	"pgup":      uv.KeyPgUp,
	"pgdown":    uv.KeyPgDown,
	"begin":     uv.KeyBegin,
	"f1":        uv.KeyF1,
	"f2":        uv.KeyF2,
	"f3":        uv.KeyF3,
	"f4":        uv.KeyF4,
	"f5":        uv.KeyF5,
	"f6":        uv.KeyF6,
	"f7":        uv.KeyF7,
	"f8":        uv.KeyF8,
	"f9":        uv.KeyF9,
	"f10":       uv.KeyF10,
	"f11":       uv.KeyF11,
	"f12":       uv.KeyF12,
}

// toUVKey converts a [KeyEvent] into an x/vt key event. The second result is
// false when the event names nothing hv can deliver, which [VT.SendKey] drops
// silently rather than erroring — losing a keystroke loudly is worse than
// losing it quietly, and the contract says so.
func toUVKey(k KeyEvent) (uv.KeyEvent, bool) {
	key := uv.Key{Mod: toUVMods(k.Mods), Text: k.Text}
	switch {
	case k.Code != "":
		r, ok := keyCodes[k.Code]
		if !ok {
			// A one-rune Code is the key itself ("a", "/", "ß"), which is how a
			// keymap table naturally spells a literal binding.
			rs := []rune(k.Code)
			if len(rs) != 1 {
				return nil, false
			}
			r = rs[0]
		}
		key.Code = r
		// A control or alt combination is not text, and x/vt's encoder decides
		// what it is instead. Text that disagrees with the modifier would make
		// it encode the literal character and drop the modifier.
		if k.Mods&(ModCtrl|ModAlt|ModSuper) != 0 {
			key.Text = ""
		}
	case k.Text != "":
		rs := []rune(k.Text)
		if len(rs) == 0 {
			return nil, false
		}
		// Multi-rune Text is a paste wearing a key's clothes; the contract has
		// Paste for that, and routing it here would lose the bracketing.
		if len(rs) > 1 {
			return nil, false
		}
		key.Code = rs[0]
	default:
		return nil, false
	}
	if !k.Press {
		// x/vt encodes releases as nothing (no program hv drives asks for the
		// Kitty keyboard protocol), and the contract lets a backend ignore
		// them. Saying so here keeps the drop in one place.
		return uv.KeyReleaseEvent(key), true
	}
	return uv.KeyPressEvent(key), true
}

func toUVMods(m Mods) uv.KeyMod {
	var out uv.KeyMod
	if m&ModShift != 0 {
		out |= uv.ModShift
	}
	if m&ModAlt != 0 {
		out |= uv.ModAlt
	}
	if m&ModCtrl != 0 {
		out |= uv.ModCtrl
	}
	if m&ModSuper != 0 {
		out |= uv.ModSuper
	}
	return out
}

// mouseButtons maps hv's buttons onto x/vt's. Wheel movements are buttons, as
// SGR 1006 and both backends have them.
var mouseButtons = map[MouseButton]uv.MouseButton{
	MouseNone:       uv.MouseNone,
	MouseLeft:       uv.MouseLeft,
	MouseMiddle:     uv.MouseMiddle,
	MouseRight:      uv.MouseRight,
	MouseWheelUp:    uv.MouseWheelUp,
	MouseWheelDown:  uv.MouseWheelDown,
	MouseWheelLeft:  uv.MouseWheelLeft,
	MouseWheelRight: uv.MouseWheelRight,
}

// toUVMouse converts a [MouseEvent] into the x/vt event shape that matches it.
//
// x/vt distinguishes click, release, wheel and motion as separate types rather
// than as an action field, and the wheel is its own type regardless of the
// action a caller claims — a wheel "release" does not exist in SGR 1006, so a
// wheel event always becomes a wheel event.
func toUVMouse(m MouseEvent) uv.MouseEvent {
	btn, ok := mouseButtons[m.Button]
	if !ok {
		btn = uv.MouseNone
	}
	mouse := uv.Mouse{X: m.X, Y: m.Y, Button: btn, Mod: toUVMods(m.Mods)}
	switch m.Button {
	case MouseWheelUp, MouseWheelDown, MouseWheelLeft, MouseWheelRight:
		return uv.MouseWheelEvent(mouse)
	}
	switch m.Action {
	case MouseRelease:
		return uv.MouseReleaseEvent(mouse)
	case MouseMotion:
		return uv.MouseMotionEvent(mouse)
	default:
		return uv.MouseClickEvent(mouse)
	}
}
