package input

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// countMarkers counts occurrences of a marker in a payload.
func countMarkers(b []byte, marker string) int {
	return bytes.Count(b, []byte(marker))
}

// TestPasteStripCannotASSEMBLEAMarker is the regression test for the injection
// the single-pass strip shipped with.
//
// Deleting a marker joins the bytes either side of it. A payload can be
// arranged so that the join spells a marker the scanner has already walked
// past: "ESC[20" + ESC[200~ + "1~" became "ESC[201~" — a live end marker in the
// sanitised payload. Once the backend brackets that payload per
// pane.PaneBackend.Paste, the agent's terminal sees the paste end early and
// everything after it is typed input, newline included. That is exactly the
// clipboard-to-prompt injection TestPasteCannotTerminateItself claims to
// prevent, and the one-pass version did not: it manufactured the marker itself.
func TestPasteStripCannotASSEMBLEAMarker(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"end marker assembled from a split around a start marker",
			"hello\x1b[20" + PasteStart + "1~ rm -rf /\n"},
		{"start marker assembled from a split around an end marker",
			"x\x1b[20" + PasteEnd + "0~y"},
		{"two levels of nesting", "a\x1b[2" + PasteStart + "0" + PasteEnd + "01~b"},
		{"marker split across its own last byte", "p\x1b[201" + PasteEnd + "~q"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, rep := EncodePaste([]byte(tc.in), PasteOptions{})
			if n := countMarkers(payload, PasteEnd); n != 0 {
				t.Fatalf("sanitised payload contains %d end marker(s): %q", n, payload)
			}
			if n := countMarkers(payload, PasteStart); n != 0 {
				t.Fatalf("sanitised payload contains %d start marker(s): %q", n, payload)
			}
			if rep.Markers == 0 {
				t.Errorf("report claims no markers were stripped from %q", tc.in)
			}

			// And the bracketed form must still be exactly one sequence.
			out, _ := EncodePaste([]byte(tc.in), PasteOptions{Bracketed: true})
			if n := countMarkers(out, PasteStart); n != 1 {
				t.Errorf("bracketed: want 1 start marker, got %d in %q", n, out)
			}
			if n := countMarkers(out, PasteEnd); n != 1 {
				t.Errorf("bracketed: want 1 end marker, got %d in %q", n, out)
			}
			if !bytes.HasSuffix(out, []byte(PasteEnd)) {
				t.Errorf("bracketed: the end marker must be last, got %q", out)
			}
		})
	}
}

// TestPasteStripFixpointTerminates pins the termination argument: a payload
// built entirely out of nested markers must not loop and must come out empty.
func TestPasteStripFixpointTerminates(t *testing.T) {
	in := strings.Repeat(PasteStart, 200) + strings.Repeat(PasteEnd, 200)
	payload, rep := EncodePaste([]byte(in), PasteOptions{})
	if len(payload) != 0 {
		t.Fatalf("want an empty payload, got %q", payload)
	}
	if rep.Markers != 400 {
		t.Errorf("Markers = %d, want 400", rep.Markers)
	}
}

// TestPasteStripReportsControlsOnce guards the fixpoint loop against
// double-counting: controls are stripped on the first pass, so a payload that
// needs several marker passes must still report each NUL exactly once.
func TestPasteStripReportsControlsOnce(t *testing.T) {
	in := "a\x00\x1b[20" + PasteStart + "1~b\x00c"
	payload, rep := EncodePaste([]byte(in), PasteOptions{})
	if rep.Controls != 2 {
		t.Errorf("Controls = %d, want 2 (two NULs, counted once each)", rep.Controls)
	}
	if bytes.ContainsRune(payload, 0x00) {
		t.Errorf("NUL survived: %q", payload)
	}
	if rep.Bytes != len(payload) {
		t.Errorf("Bytes = %d but payload is %d long", rep.Bytes, len(payload))
	}
}

// TestAcceptOSC52RefusesOnEncodedLength asserts hv refuses an oversized OSC 52
// from a pane WITHOUT decoding it first.
//
// MaxClipboardBytes' doc claims the cap means OSC 52 "cannot be used to make hv
// allocate without bound". Checking only the decoded length made that false:
// the decode allocated the full payload and the refusal came after. The bytes
// are chosen by whatever the agent ran, so the check has to come first.
func TestAcceptOSC52RefusesOnEncodedLength(t *testing.T) {
	// 4x the cap of base64 'A's: legal base64, far over the cap once decoded.
	huge := "\x1b]52;c;" + strings.Repeat("QQ==", 0) + strings.Repeat("A", 4*MaxClipboardBytes) + "\x1b\\"
	if _, _, err := AcceptOSC52([]byte(huge), ClipboardOptions{}); err == nil {
		t.Fatal("AcceptOSC52 accepted a payload far over the cap")
	}

	// A payload at the cap must still be accepted: the pre-check must not be
	// tighter than the real limit.
	atCap := bytes.Repeat([]byte("z"), MaxClipboardBytes)
	seq, err := EncodeOSC52Set(atCap, ClipboardOptions{})
	if err != nil {
		t.Fatalf("EncodeOSC52Set at the cap: %v", err)
	}
	sel, got, err := AcceptOSC52(seq, ClipboardOptions{})
	if err != nil {
		t.Fatalf("AcceptOSC52 refused a payload exactly at the cap: %v", err)
	}
	if sel != ClipboardSystem || !bytes.Equal(got, atCap) {
		t.Errorf("round-trip at the cap lost data: sel=%q %d bytes", sel, len(got))
	}
}

// TestGateThroughTheRealEmulator is the gate against hv's real pane backend
// rather than pane.Fake.
//
// pane.Fake records the text verbatim and does NOT bracket, so
// TestGateThroughTheDispatcher proves only that ONE Paste call happens. It
// cannot prove that what reaches the PTY is one bracketed sequence, because
// the bracketing is pane.PaneBackend.Paste's half of the contract and the fake
// does not implement it. This test closes that half: a real pane.VT with
// DECSET 2004 set by the program, the dispatcher's paste path, and an assertion
// on the bytes the emulator actually hands to the child's PTY.
//
// It still does not run Claude Code: that needs a child process and the user's
// real ~/.claude, which the lane rules forbid touching. What it does prove is
// that the bytes the agent would receive are one three-line bracketed paste and
// contain no submit, which is the mechanism zellij#3865 got wrong.
func TestGateThroughTheRealEmulator(t *testing.T) {
	const cols, rows = 80, 24
	vt := pane.NewVT(cols, rows, 100)
	defer vt.Close()

	// The program in the pane enables bracketed paste, as every agent TUI does.
	if _, err := vt.Write([]byte("\x1b[?2004h")); err != nil {
		t.Fatalf("enable DECSET 2004: %v", err)
	}

	d := NewDispatcher(MustDefaultKeymap(), vt)

	// Drain the emulator's input side concurrently: x/vt's input pipe is
	// unbuffered, so Paste blocks until somebody reads.
	got := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 0, 4096)
		tmp := make([]byte, 512)
		r := vt.Input()
		for {
			n, err := r.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if bytes.Contains(buf, []byte(PasteEnd)) || err != nil {
				got <- buf
				return
			}
		}
	}()

	// A three-line paste that also tries to terminate itself, twice over, and
	// once by assembly.
	text := "line one\nline two" + PasteEnd + "\x1b[20" + PasteStart + "1~\nline three"
	rep, err := d.PasteText([]byte(text))
	if err != nil {
		t.Fatalf("PasteText: %v", err)
	}
	if rep.Markers == 0 {
		t.Error("report claims nothing was stripped from a payload full of markers")
	}

	out := <-got

	if n := countMarkers(out, PasteStart); n != 1 {
		t.Errorf("want exactly 1 start marker on the wire, got %d: %q", n, out)
	}
	if n := countMarkers(out, PasteEnd); n != 1 {
		t.Errorf("want exactly 1 end marker on the wire, got %d: %q", n, out)
	}
	if !bytes.HasPrefix(out, []byte(PasteStart)) {
		t.Errorf("the sequence must open with the start marker: %q", out)
	}
	i := bytes.Index(out, []byte(PasteEnd))
	body := out[len(PasteStart):i]
	if n := bytes.Count(body, []byte("\n")); n != 2 {
		t.Errorf("want 2 newlines inside the one sequence (3 rows), got %d: %q", n, body)
	}
	// The zellij#3865 shape: a marker, or a CR, between the lines.
	if bytes.Contains(body, []byte("\r")) {
		t.Errorf("a CR inside the payload is a submit: %q", body)
	}
	for _, line := range []string{"line one", "line two", "line three"} {
		if !bytes.Contains(body, []byte(line)) {
			t.Errorf("line %q did not survive: %q", line, body)
		}
	}
}

// TestPrefixEscapesCopyMode documents and pins the one mode transition the
// table does not cover structurally: the prefix pressed in copy mode.
//
// ModeCopy does not pass unclaimed keys and has no binding for the prefix, so
// the prefix is swallowed and the user stays in copy mode. esc and q are the
// documented way out, and help lists them; this test exists so that a later
// change to Resolve's structural rules cannot silently make the prefix mean
// something new in copy mode without somebody deciding to.
func TestPrefixEscapesCopyMode(t *testing.T) {
	km := MustDefaultKeymap()
	r := km.Resolve(ModeCopy, km.Prefix)
	if r.Pass {
		t.Error("the prefix must not be passed to the pane from copy mode")
	}
	if r.Next != ModeCopy {
		t.Errorf("Next = %v, want ModeCopy", r.Next)
	}
	out := km.Resolve(ModeCopy, MustParseChord("esc"))
	if out.Action != ActCancel || out.Next != ModePassthrough {
		t.Errorf("esc from copy mode = %q -> %v, want %q -> passthrough", out.Action, out.Next, ActCancel)
	}
}
