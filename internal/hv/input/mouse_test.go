package input

import (
	"errors"
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

func TestEncodeMouseSGR(t *testing.T) {
	t.Parallel()
	// Sources throughout: xterm ctlseqs, "Mouse Tracking" for the button and
	// modifier bits, and "Extended coordinates" (SGR 1006) for the
	// CSI < Pb ; Px ; Py M/m form with 1-based decimal coordinates.
	cases := []struct {
		name string
		ev   pane.MouseEvent
		want string
	}{
		{"left press at origin",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseLeft, Action: pane.MousePress},
			"\x1b[<0;1;1M"},
		{"left release",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseLeft, Action: pane.MouseRelease},
			"\x1b[<0;1;1m"},
		{"middle press",
			pane.MouseEvent{X: 4, Y: 2, Button: pane.MouseMiddle, Action: pane.MousePress},
			"\x1b[<1;5;3M"},
		{"right press",
			pane.MouseEvent{X: 4, Y: 2, Button: pane.MouseRight, Action: pane.MousePress},
			"\x1b[<2;5;3M"},
		{"left drag sets the motion bit (32)",
			pane.MouseEvent{X: 9, Y: 9, Button: pane.MouseLeft, Action: pane.MouseMotion},
			"\x1b[<32;10;10M"},
		{"right drag",
			pane.MouseEvent{X: 1, Y: 1, Button: pane.MouseRight, Action: pane.MouseMotion},
			"\x1b[<34;2;2M"},
		{"buttonless motion is 3+32",
			pane.MouseEvent{X: 1, Y: 1, Button: pane.MouseNone, Action: pane.MouseMotion},
			"\x1b[<35;2;2M"},
		{"wheel up is button 64",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseWheelUp, Action: pane.MousePress},
			"\x1b[<64;1;1M"},
		{"wheel down is 65",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseWheelDown, Action: pane.MousePress},
			"\x1b[<65;1;1M"},
		{"wheel left is 66",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseWheelLeft, Action: pane.MousePress},
			"\x1b[<66;1;1M"},
		{"wheel right is 67",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseWheelRight, Action: pane.MousePress},
			"\x1b[<67;1;1M"},
		{"shift adds 4",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseLeft, Action: pane.MousePress, Mods: pane.ModShift},
			"\x1b[<4;1;1M"},
		{"alt adds 8",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseLeft, Action: pane.MousePress, Mods: pane.ModAlt},
			"\x1b[<8;1;1M"},
		{"ctrl adds 16",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseLeft, Action: pane.MousePress, Mods: pane.ModCtrl},
			"\x1b[<16;1;1M"},
		{"all three modifiers",
			pane.MouseEvent{X: 0, Y: 0, Button: pane.MouseLeft, Action: pane.MousePress,
				Mods: pane.ModShift | pane.ModAlt | pane.ModCtrl},
			"\x1b[<28;1;1M"},
		{"ctrl+wheel (the zoom gesture) keeps both bits",
			pane.MouseEvent{X: 3, Y: 3, Button: pane.MouseWheelUp, Action: pane.MousePress, Mods: pane.ModCtrl},
			"\x1b[<80;4;4M"},
	}
	for _, c := range cases {
		if got := string(EncodeMouseSGR(c.ev)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// TestMouseBeyondColumn223 is why hv emits SGR and nothing else.
//
// The legacy X10 encoding sends coordinate+32 as ONE byte, so column 224 does
// not fit. A terminal that emits it anyway wraps, which is how a click in
// column 230 lands in column 6. SGR's parameters are decimal text and have no
// such limit.
func TestMouseBeyondColumn223(t *testing.T) {
	t.Parallel()
	ev := pane.MouseEvent{X: 299, Y: 249, Button: pane.MouseLeft, Action: pane.MousePress}
	if got, want := string(EncodeMouseSGR(ev)), "\x1b[<0;300;250M"; got != want {
		t.Errorf("SGR at column 300: got %q, want %q", got, want)
	}
	if _, err := EncodeMouseX10(ev); !errors.Is(err, ErrMouseRange) {
		t.Errorf("X10 at column 300: err = %v, want ErrMouseRange", err)
	}
	// The last column X10 can carry, and the first it cannot.
	last := pane.MouseEvent{X: X10MouseMax - 1, Y: 0, Button: pane.MouseLeft, Action: pane.MousePress}
	got, err := EncodeMouseX10(last)
	if err != nil {
		t.Fatalf("X10 at the limit: %v", err)
	}
	if want := string([]byte{0x1b, '[', 'M', 32, byte(X10MouseMax + 32), 33}); string(got) != want {
		t.Errorf("X10 at the limit: got %q, want %q", got, want)
	}
	over := pane.MouseEvent{X: X10MouseMax, Y: 0, Button: pane.MouseLeft, Action: pane.MousePress}
	if _, err := EncodeMouseX10(over); !errors.Is(err, ErrMouseRange) {
		t.Errorf("X10 one past the limit: err = %v, want ErrMouseRange", err)
	}
	// Round-tripping the same far-right coordinate through SGR is lossless,
	// which is the whole claim.
	back, n, err := DecodeMouseSGR(EncodeMouseSGR(ev))
	if err != nil || n == 0 {
		t.Fatalf("decode: %v", err)
	}
	if back != ev {
		t.Errorf("round-trip at column 300: got %+v, want %+v", back, ev)
	}
}

func TestMouseSGRRoundTrip(t *testing.T) {
	t.Parallel()
	buttons := []pane.MouseButton{
		pane.MouseNone, pane.MouseLeft, pane.MouseMiddle, pane.MouseRight,
		pane.MouseWheelUp, pane.MouseWheelDown, pane.MouseWheelLeft, pane.MouseWheelRight,
	}
	actions := []pane.MouseAction{pane.MousePress, pane.MouseRelease, pane.MouseMotion}
	mods := []pane.Mods{0, pane.ModShift, pane.ModAlt, pane.ModCtrl, pane.ModShift | pane.ModCtrl}
	coords := [][2]int{{0, 0}, {1, 2}, {79, 23}, {222, 222}, {223, 223}, {999, 1000}}

	for _, b := range buttons {
		for _, a := range actions {
			// A buttonless press is not a real event, and a wheel notch has no
			// release: SGR cannot represent either, so neither is asserted.
			if b == pane.MouseNone && a != pane.MouseMotion {
				continue
			}
			if IsWheel(b) && a != pane.MousePress {
				continue
			}
			for _, m := range mods {
				for _, xy := range coords {
					ev := pane.MouseEvent{X: xy[0], Y: xy[1], Button: b, Action: a, Mods: m}
					enc := EncodeMouseSGR(ev)
					got, n, err := DecodeMouseSGR(enc)
					if err != nil {
						t.Fatalf("decode %q (%+v): %v", enc, ev, err)
					}
					if n != len(enc) {
						t.Errorf("decode %q consumed %d of %d bytes", enc, n, len(enc))
					}
					if got != ev {
						t.Errorf("round-trip %q: got %+v, want %+v", enc, got, ev)
					}
				}
			}
		}
	}
}

func TestDecodeMouseSGRConsumesOnlyItsOwnReport(t *testing.T) {
	t.Parallel()
	// A stream reader hands us whatever arrived. The decoder must take exactly
	// one report and say how many bytes that was, so the rest stays in the
	// buffer.
	stream := []byte("\x1b[<0;10;20M\x1b[<0;10;20mtrailing")
	ev, n, err := DecodeMouseSGR(stream)
	if err != nil {
		t.Fatal(err)
	}
	if n != 11 {
		t.Fatalf("consumed %d bytes, want 11", n)
	}
	if ev.Action != pane.MousePress || ev.X != 9 || ev.Y != 19 {
		t.Errorf("first report = %+v", ev)
	}
	ev2, n2, err := DecodeMouseSGR(stream[n:])
	if err != nil {
		t.Fatal(err)
	}
	if ev2.Action != pane.MouseRelease || n2 != 11 {
		t.Errorf("second report = %+v (%d bytes)", ev2, n2)
	}
}

func TestDecodeMouseSGRRejects(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"empty":            "",
		"not a CSI":        "0;1;1M",
		"legacy X10":       "\x1b[M\x20\x21\x21",
		"truncated":        "\x1b[<0;1;1",
		"too few params":   "\x1b[<0;1M",
		"too many params":  "\x1b[<0;1;1;1M",
		"empty param":      "\x1b[<0;;1M",
		"garbage byte":     "\x1b[<0;1;x1M",
		"overlong param":   "\x1b[<0;11111111111;1M",
		"no final byte":    "\x1b[<0;1;1X",
		"trailing semicol": "\x1b[<0;1;1;M",
	}
	for name, in := range cases {
		if _, n, err := DecodeMouseSGR([]byte(in)); err == nil {
			t.Errorf("%s: %q accepted (%d bytes)", name, in, n)
		} else if !errors.Is(err, ErrMouseSyntax) {
			t.Errorf("%s: err = %v, want ErrMouseSyntax", name, err)
		}
	}
}

func TestMouseNegativeCoordinatesAreClamped(t *testing.T) {
	t.Parallel()
	// Pane-local coordinates can briefly go negative while a drag leaves the
	// pane. Clamping beats emitting a protocol-illegal 0 or a negative
	// parameter, which some terminals parse as a different sequence entirely.
	ev := pane.MouseEvent{X: -5, Y: -1, Button: pane.MouseLeft, Action: pane.MouseMotion}
	if got, want := string(EncodeMouseSGR(ev)), "\x1b[<32;1;1M"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if _, err := EncodeMouseX10(ev); !errors.Is(err, ErrMouseRange) {
		t.Errorf("X10 negative: err = %v, want ErrMouseRange", err)
	}
}

func TestIsWheel(t *testing.T) {
	t.Parallel()
	for _, b := range []pane.MouseButton{pane.MouseWheelUp, pane.MouseWheelDown, pane.MouseWheelLeft, pane.MouseWheelRight} {
		if !IsWheel(b) {
			t.Errorf("IsWheel(%v) = false", b)
		}
	}
	for _, b := range []pane.MouseButton{pane.MouseNone, pane.MouseLeft, pane.MouseMiddle, pane.MouseRight} {
		if IsWheel(b) {
			t.Errorf("IsWheel(%v) = true", b)
		}
	}
}

func TestEncodeMouseX10LosesTheReleasedButton(t *testing.T) {
	t.Parallel()
	// Documented limitation, asserted so nobody "fixes" the encoder into
	// emitting something a terminal would misread: X10 has no way to say which
	// button was released, so every release is button 3.
	left := pane.MouseEvent{Button: pane.MouseLeft, Action: pane.MouseRelease}
	right := pane.MouseEvent{Button: pane.MouseRight, Action: pane.MouseRelease}
	a, err := EncodeMouseX10(left)
	if err != nil {
		t.Fatal(err)
	}
	b, err := EncodeMouseX10(right)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Errorf("X10 releases differ (%q vs %q); the encoding cannot carry that", a, b)
	}
	if a[3] != 3+32 {
		t.Errorf("X10 release button byte = %d, want %d", a[3], 3+32)
	}
}
