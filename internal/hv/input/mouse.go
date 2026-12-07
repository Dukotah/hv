package input

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// Mouse encoding errors.
var (
	// ErrMouseRange is returned by [EncodeMouseX10] for a coordinate the legacy
	// encoding cannot carry. It is the reason hv emits SGR 1006 and nothing
	// else; see [EncodeMouseX10].
	ErrMouseRange = errors.New("input: coordinate out of range for the legacy X10 mouse encoding")
	// ErrMouseSyntax is returned by [DecodeMouseSGR] for input that is not an
	// SGR mouse report.
	ErrMouseSyntax = errors.New("input: not an SGR 1006 mouse report")
)

// X10MouseMax is the largest cell coordinate the legacy mouse encoding can
// express: it sends coordinate+32 as one byte, so 223 is the last column that
// fits below 0xff. Column 224 and beyond are where the legacy encoding breaks,
// which on a modern wide terminal is an ordinary window.
const X10MouseMax = 223

// Mouse button bit values in the SGR/X10 button parameter.
//
// Source: xterm ctlseqs, "Mouse Tracking". The low two bits are the button
// (0 left, 1 middle, 2 right, 3 release-or-none), bit 2 (4) is shift, bit 3 (8)
// is meta, bit 4 (16) is ctrl, bit 5 (32) is motion, bit 6 (64) marks the wheel
// and the two extra buttons 4/5, and bit 7 (128) marks buttons 8-11.
const (
	mouseBitShift  = 4
	mouseBitMeta   = 8
	mouseBitCtrl   = 16
	mouseBitMotion = 32
	mouseBitWheel  = 64
	mouseBitExtra  = 128

	// mouseNoButton is the "button 3" code: a release in the legacy encoding,
	// and a buttonless motion when bit 5 is also set (35 = 3+32).
	mouseNoButton = 3
)

// buttonCode maps a [pane.MouseButton] onto its SGR button number.
//
// Source: xterm ctlseqs — the wheel is reported as presses of buttons 4 and 5,
// encoded as 64 and 65, and horizontal wheel as 66 and 67.
var buttonCode = map[pane.MouseButton]int{
	pane.MouseLeft:       0,
	pane.MouseMiddle:     1,
	pane.MouseRight:      2,
	pane.MouseWheelUp:    mouseBitWheel + 0,
	pane.MouseWheelDown:  mouseBitWheel + 1,
	pane.MouseWheelLeft:  mouseBitWheel + 2,
	pane.MouseWheelRight: mouseBitWheel + 3,
}

var codeButton = func() map[int]pane.MouseButton {
	m := make(map[int]pane.MouseButton, len(buttonCode))
	for b, c := range buttonCode {
		m[c] = b
	}
	return m
}()

// IsWheel reports whether a button is a wheel notch rather than a real button.
// Wheel notches have no release event, which both encoders and the pane's
// drag tracking need to know.
func IsWheel(b pane.MouseButton) bool {
	return b >= pane.MouseWheelUp && b <= pane.MouseWheelRight
}

// EncodeMouseSGR encodes a mouse event in SGR 1006 mode.
//
// Source: xterm ctlseqs, "Extended coordinates" / SGR mouse mode 1006:
//
//	CSI < Pb ; Px ; Py M   for a press or motion
//	CSI < Pb ; Px ; Py m   for a release
//
// with Px/Py 1-based decimal and Pb the same button+modifier parameter as the
// legacy encoding. Because the parameters are decimal text rather than single
// bytes, 1006 has no coordinate limit — which is the entire reason hv emits it
// and not the X10 form (see [X10MouseMax]).
//
// hv emits 1006 unconditionally when the program has enabled any mouse
// reporting. It does not implement 1005 (UTF-8) or 1015 (urxvt): 1005 is
// ambiguous by construction and 1015 collides with other CSI sequences, both of
// which xterm's own documentation says about them.
//
// The event's coordinates are pane-local and 0-based, as [pane.Region] and the
// rest of hv's cell coordinates are; the +1 to protocol coordinates happens
// here, in one place.
func EncodeMouseSGR(e pane.MouseEvent) []byte {
	pb := sgrButtonParam(e)
	x, y := e.X+1, e.Y+1
	if x < 1 {
		x = 1
	}
	if y < 1 {
		y = 1
	}
	final := byte('M')
	if e.Action == pane.MouseRelease {
		final = 'm'
	}
	s := "\x1b[<" + strconv.Itoa(pb) + ";" + strconv.Itoa(x) + ";" + strconv.Itoa(y)
	return append([]byte(s), final)
}

// sgrButtonParam builds Pb: button, modifiers, and the motion bit.
func sgrButtonParam(e pane.MouseEvent) int {
	code, ok := buttonCode[e.Button]
	if !ok {
		code = mouseNoButton
	}
	if e.Action == pane.MouseMotion {
		// A drag reports the held button with bit 5 set; a buttonless move
		// reports 3+32 = 35. Source: xterm ctlseqs, "Button-event tracking"
		// and "Any-event tracking".
		code |= mouseBitMotion
	}
	if e.Mods&pane.ModShift != 0 {
		code |= mouseBitShift
	}
	if e.Mods&pane.ModAlt != 0 {
		code |= mouseBitMeta
	}
	if e.Mods&pane.ModCtrl != 0 {
		code |= mouseBitCtrl
	}
	return code
}

// DecodeMouseSGR parses one SGR 1006 report from the front of b and returns the
// event plus how many bytes it consumed.
//
// It exists so the encoder is round-trip testable, and because hv is also a
// terminal: a pane's own program emits these when hv's outer terminal has mouse
// reporting on, and the daemon forwards them.
func DecodeMouseSGR(b []byte) (pane.MouseEvent, int, error) {
	var e pane.MouseEvent
	if len(b) < 6 || b[0] != 0x1b || b[1] != '[' || b[2] != '<' {
		return e, 0, ErrMouseSyntax
	}
	i := 3
	nums := make([]int, 0, 3)
	cur, digits := 0, 0
	for ; i < len(b); i++ {
		c := b[i]
		switch {
		case c >= '0' && c <= '9':
			if digits > 9 {
				return e, 0, fmt.Errorf("%w: parameter too long", ErrMouseSyntax)
			}
			cur = cur*10 + int(c-'0')
			digits++
		case c == ';':
			if digits == 0 {
				return e, 0, fmt.Errorf("%w: empty parameter", ErrMouseSyntax)
			}
			nums = append(nums, cur)
			cur, digits = 0, 0
		case c == 'M' || c == 'm':
			if digits == 0 {
				return e, 0, fmt.Errorf("%w: empty parameter", ErrMouseSyntax)
			}
			nums = append(nums, cur)
			if len(nums) != 3 {
				return e, 0, fmt.Errorf("%w: want 3 parameters, got %d", ErrMouseSyntax, len(nums))
			}
			return decodeMouseParams(nums[0], nums[1], nums[2], c == 'm'), i + 1, nil
		default:
			return e, 0, fmt.Errorf("%w: unexpected byte %q", ErrMouseSyntax, c)
		}
	}
	// Ran out of input before the final byte: an incomplete report, which a
	// stream reader must wait on rather than treat as garbage.
	return e, 0, fmt.Errorf("%w: truncated", ErrMouseSyntax)
}

func decodeMouseParams(pb, px, py int, release bool) pane.MouseEvent {
	var e pane.MouseEvent
	e.X, e.Y = px-1, py-1
	if e.X < 0 {
		e.X = 0
	}
	if e.Y < 0 {
		e.Y = 0
	}
	if pb&mouseBitShift != 0 {
		e.Mods |= pane.ModShift
	}
	if pb&mouseBitMeta != 0 {
		e.Mods |= pane.ModAlt
	}
	if pb&mouseBitCtrl != 0 {
		e.Mods |= pane.ModCtrl
	}
	motion := pb&mouseBitMotion != 0
	base := pb & ^(mouseBitShift | mouseBitMeta | mouseBitCtrl | mouseBitMotion)
	if b, ok := codeButton[base]; ok && base != mouseNoButton {
		e.Button = b
	} else {
		e.Button = pane.MouseNone
	}
	switch {
	case release:
		e.Action = pane.MouseRelease
	case motion:
		e.Action = pane.MouseMotion
	default:
		e.Action = pane.MousePress
	}
	return e
}

// EncodeMouseX10 encodes a mouse event in the legacy X10 form,
// CSI M Cb Cx Cy with each parameter sent as a single byte at value+32.
//
// hv does not use this. It exists to be tested, because "SGR at minimum" is a
// claim about a failure this function demonstrates: past [X10MouseMax] the
// coordinate does not fit in a byte and there is no legal encoding, so this
// returns [ErrMouseRange] where [EncodeMouseSGR] keeps working. A terminal that
// emits X10 anyway wraps the coordinate, which is how clicks in column 230 land
// in column 6.
func EncodeMouseX10(e pane.MouseEvent) ([]byte, error) {
	if e.X < 0 || e.Y < 0 || e.X+1 > X10MouseMax || e.Y+1 > X10MouseMax {
		return nil, fmt.Errorf("%w: (%d,%d) exceeds %d", ErrMouseRange, e.X, e.Y, X10MouseMax)
	}
	pb := sgrButtonParam(e)
	if e.Action == pane.MouseRelease {
		// X10 cannot say which button was released: every release is button 3.
		pb = mouseNoButton | (pb & (mouseBitShift | mouseBitMeta | mouseBitCtrl))
	}
	if pb+32 > 0xff {
		return nil, fmt.Errorf("%w: button parameter %d", ErrMouseRange, pb)
	}
	return []byte{0x1b, '[', 'M', byte(pb + 32), byte(e.X + 1 + 32), byte(e.Y + 1 + 32)}, nil
}
