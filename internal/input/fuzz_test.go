package input

import (
	"bytes"
	"testing"
)

// Fuzz targets for input (issue #73): pasted text (the clipboard is anything
// any program put there), OSC 52 and SGR mouse reports (a pane's program emits
// them), and key chords (the config file).
//
// Run one locally with, for example:
//
//	go test -run='^$' -fuzz='^FuzzEncodePaste$' -fuzztime=60s ./internal/input

// FuzzEncodePaste checks the paste gate (ADR-001, invariant 2 in AGENTS.md)
// on arbitrary clipboard bytes and options. Properties:
//   - bracketed output is exactly one start marker, the payload, one end
//     marker: one paste, never several;
//   - no paste marker survives in the payload, whatever joins the strip made;
//   - NUL never survives; with StripControls no C0 control but tab and
//     newline survives; without KeepCRLF no carriage return survives;
//   - the payload is never longer than the cap, and Truncated says whether
//     the cap was hit;
//   - sanitising is idempotent: the payload, pasted again, comes out unchanged.
func FuzzEncodePaste(f *testing.F) {
	f.Add([]byte("line one\nline two\r\nline three\r"), true, 0, false, false)
	f.Add([]byte("a\x1b[201~\nrm -rf ~\n"), true, 0, false, false)
	f.Add([]byte("\x1b[20\x1b[200~1~echo pwned\n"), true, 0, false, false)
	f.Add([]byte("\x1b[2\x1b[20\x1b[200~0~1~~"), true, 0, false, true)
	f.Add([]byte("\x00nul\x07bel\x0cff\t"), false, 0, false, true)
	f.Add([]byte("é漢😀"), true, 5, false, false)
	f.Add([]byte("crlf\r\n"), true, -1, true, false)
	f.Fuzz(func(t *testing.T, text []byte, bracketed bool, maxBytes int, keepCRLF, stripControls bool) {
		opt := PasteOptions{Bracketed: bracketed, MaxBytes: maxBytes % 4096, KeepCRLF: keepCRLF, StripControls: stripControls}
		out, rep := EncodePaste(text, opt)

		payload := out
		if bracketed {
			if !bytes.HasPrefix(out, []byte(PasteStart)) || !bytes.HasSuffix(out, []byte(PasteEnd)) {
				t.Fatalf("bracketed paste not wrapped in one marker pair: %q", out)
			}
			payload = out[len(PasteStart) : len(out)-len(PasteEnd)]
		}
		if bytes.Contains(payload, []byte(PasteStart)) || bytes.Contains(payload, []byte(PasteEnd)) {
			t.Fatalf("a paste marker survived sanitising: %q -> %q", text, payload)
		}
		if bytes.IndexByte(payload, 0) >= 0 {
			t.Fatalf("NUL survived: %q", payload)
		}
		if !keepCRLF && bytes.IndexByte(payload, '\r') >= 0 {
			t.Fatalf("CR survived without KeepCRLF: %q", payload)
		}
		if stripControls {
			for _, b := range payload {
				if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
					t.Fatalf("control 0x%02x survived StripControls: %q", b, payload)
				}
			}
		}
		if rep.Bytes != len(payload) {
			t.Fatalf("report says %d bytes, payload is %d", rep.Bytes, len(payload))
		}
		limit := opt.MaxBytes
		if limit == 0 {
			limit = MaxPasteBytes
		}
		if limit > 0 {
			if len(payload) > limit {
				t.Fatalf("payload %d bytes over the %d cap", len(payload), limit)
			}
			if rep.Truncated != (len(text) > limit) {
				t.Fatalf("Truncated = %v for %d bytes against a %d cap", rep.Truncated, len(text), limit)
			}
		} else if rep.Truncated {
			t.Fatal("Truncated with no cap")
		}
		if PasteWillSubmit(text, opt) && bracketed {
			t.Fatal("a bracketed paste claims it will submit")
		}

		// Idempotence. The cap is lifted for the second pass: it has already
		// been applied, and a payload exactly at the cap must not be cut again.
		opt2 := opt
		opt2.Bracketed, opt2.MaxBytes = false, -1
		again, rep2 := EncodePaste(payload, opt2)
		if !bytes.Equal(again, payload) || rep2.Markers != 0 {
			t.Fatalf("sanitising is not idempotent: %q -> %q (markers %d)", payload, again, rep2.Markers)
		}
	})
}

// FuzzDecodeMouseSGR feeds a pane's would-be mouse report to the decoder.
// Properties: it never claims to consume more than it was given, a success
// consumed a whole report ending in M or m, and the decoded event re-encodes
// to a report that decodes to the same event.
func FuzzDecodeMouseSGR(f *testing.F) {
	f.Add([]byte("\x1b[<0;10;20M"))
	f.Add([]byte("\x1b[<0;10;20m"))
	f.Add([]byte("\x1b[<35;1;1Mtrailing"))
	f.Add([]byte("\x1b[<64;300;2M"))
	f.Add([]byte("\x1b[<28;0;0M"))
	f.Add([]byte("\x1b[<9999999999;1;1M"))
	f.Add([]byte("\x1b[<;1;1M"))
	f.Fuzz(func(t *testing.T, b []byte) {
		ev, n, err := DecodeMouseSGR(b)
		if err != nil {
			if n != 0 {
				t.Fatalf("error with %d bytes consumed", n)
			}
			return
		}
		if n < 6 || n > len(b) || (b[n-1] != 'M' && b[n-1] != 'm') {
			t.Fatalf("consumed %d of %d bytes: %q", n, len(b), b)
		}
		if ev.X < 0 || ev.Y < 0 {
			t.Fatalf("negative coordinate: %+v", ev)
		}
		enc := EncodeMouseSGR(ev)
		ev2, n2, err := DecodeMouseSGR(enc)
		if err != nil || n2 != len(enc) {
			t.Fatalf("re-encoded report %q does not decode: %v (n %d)", enc, err, n2)
		}
		if ev2 != ev {
			t.Fatalf("mouse round trip: %+v -> %q -> %+v", ev, enc, ev2)
		}
		_, _ = EncodeMouseX10(ev)
	})
}

// FuzzAcceptOSC52 is the inbound clipboard policy on arbitrary bytes from a
// pane. Properties: a query is never honoured; accepted data never exceeds
// the cap; and an accepted set with a valid selection re-encodes to a
// sequence that is accepted with the same selection and data.
func FuzzAcceptOSC52(f *testing.F) {
	f.Add([]byte("\x1b]52;c;aGVsbG8=\x1b\\"), 0)
	f.Add([]byte("\x1b]52;;aGVsbG8=\x07"), 0)
	f.Add([]byte("\x1b]52;c;?\x07"), 0)
	f.Add([]byte("\x1b]52;p;!!!!\x07"), 0)
	f.Add([]byte("\x1b]52;c;AAAAAAAAAAAA\x07"), 4)
	f.Add([]byte("\x1b]52;c;\x1b\\"), -1)
	f.Fuzz(func(t *testing.T, b []byte, maxBytes int) {
		opt := ClipboardOptions{MaxBytes: maxBytes % 1024}
		sel, data, err := AcceptOSC52(b, opt)
		if err != nil {
			return
		}
		if _, _, query, _ := DecodeOSC52(b); query {
			t.Fatal("a pane's OSC 52 query was honoured")
		}
		if c := opt.cap(); c >= 0 && len(data) > c {
			t.Fatalf("accepted %d bytes against a %d cap", len(data), c)
		}
		enc, err := EncodeOSC52Set(data, ClipboardOptions{Selection: sel, MaxBytes: opt.MaxBytes})
		if err != nil {
			return // a selection hv would not itself emit
		}
		sel2, data2, err := AcceptOSC52(enc, opt)
		if err != nil || sel2 != sel || !bytes.Equal(data2, data) {
			t.Fatalf("OSC 52 round trip: %q -> %q (%v)", b, enc, err)
		}
	})
}

// FuzzParseChord reads a chord as the config file would spell it. Properties:
// a parsed chord prints in a form that parses back to itself; the key event it
// stands for maps back to the same chord; and it encodes to pane bytes under
// every capability set without panicking.
func FuzzParseChord(f *testing.F) {
	for _, s := range []string{"ctrl+b", "C-a", "ctrl++", "shift+a", "ctrl+shift+A", "alt+escape", "super+F5", " ", "+", "ctrl+", "meta+ctrl+alt+shift+super+x", "é", "shift+漢"} {
		f.Add(s)
	}
	caps := []Caps{{}, {CursorKeyApp: true, ModifyOtherKeys: 2}, {Kitty: true}}
	f.Fuzz(func(t *testing.T, s string) {
		c, err := ParseChord(s)
		if err != nil {
			return
		}
		if c.Name == "" {
			t.Fatalf("ParseChord(%q) gave an empty name", s)
		}
		back, err := ParseChord(c.String())
		if err != nil || back != c {
			t.Fatalf("ParseChord(%q) = %+v, which prints as %q and parses to %+v (%v)", s, c, c.String(), back, err)
		}
		if got := ChordOf(c.Event()); got != c {
			t.Fatalf("chord %+v -> event %+v -> chord %+v", c, c.Event(), got)
		}
		for _, cp := range caps {
			_ = EncodeKey(c.Event(), cp)
		}
		_ = c.Pretty()
	})
}
