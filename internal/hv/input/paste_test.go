package input

import (
	"bytes"
	"strings"
	"testing"
)

// countingWriter records every Write separately. It is the instrument for the
// gate: zellij#3865 is not "the bytes were wrong", it is "there were N writes".
type countingWriter struct {
	writes [][]byte
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes = append(w.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (w *countingWriter) all() []byte { return bytes.Join(w.writes, nil) }

// TestGateMultiLinePasteIsOneSequence is THE GATE.
//
// Zellij's native Windows port shipped with multi-line paste broken: each
// pasted line submitted separately (zellij#3865), which makes a multiplexer
// useless for agent work. ADR-001's Phase 0 spike proved charmbracelet/x/vt
// does not have that bug — a three-line Paste() into real Claude Code arrived
// as ONE three-row prompt, unsubmitted. docs/ROADMAP.md makes that a permanent
// gate, and this is hv's side of it: the input layer must produce one bracketed
// sequence, not N line writes.
func TestGateMultiLinePasteIsOneSequence(t *testing.T) {
	t.Parallel()
	text := "line one\nline two\nline three"
	if n := Lines([]byte(text)); n != 3 {
		t.Fatalf("test fixture is not three lines: %d", n)
	}

	out, rep := EncodePaste([]byte(text), PasteOptions{Bracketed: true})
	got := string(out)

	if want := PasteStart + text + PasteEnd; got != want {
		t.Fatalf("paste = %q, want %q", got, want)
	}
	if n := strings.Count(got, PasteStart); n != 1 {
		t.Errorf("%d start markers, want exactly 1", n)
	}
	if n := strings.Count(got, PasteEnd); n != 1 {
		t.Errorf("%d end markers, want exactly 1", n)
	}
	// The newlines are still in there, between the markers, where the program
	// reads them as text rather than as submits.
	if n := strings.Count(got, "\n"); n != 2 {
		t.Errorf("%d newlines survived, want 2", n)
	}
	// No per-line bracketing: that is the exact zellij shape.
	if strings.Contains(strings.TrimSuffix(got, PasteEnd), PasteEnd) {
		t.Error("an end marker appears before the last line: this is zellij#3865")
	}
	if rep.Markers != 0 || rep.Truncated || rep.Bytes != len(text) {
		t.Errorf("report = %+v, want a clean pass-through", rep)
	}
}

// TestGateOneWriteOneSequence is the other half of the gate: the bytes are
// correct AND they reach the PTY in a single write. A caller that encodes
// correctly and then writes line by line has reintroduced the bug.
func TestGateOneWriteOneSequence(t *testing.T) {
	t.Parallel()
	w := &countingWriter{}
	text := []byte("a\nb\nc\nd\ne")
	rep, err := WritePaste(w, text, PasteOptions{Bracketed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.writes) != 1 {
		t.Fatalf("%d writes, want exactly 1: %q", len(w.writes), w.writes)
	}
	if want := PasteStart + string(text) + PasteEnd; string(w.all()) != want {
		t.Errorf("wrote %q, want %q", w.all(), want)
	}
	if rep.Bytes != len(text) {
		t.Errorf("report = %+v", rep)
	}
	// An empty paste writes nothing at all rather than a pair of bare markers.
	w2 := &countingWriter{}
	if _, err := WritePaste(w2, nil, PasteOptions{Bracketed: false}); err != nil {
		t.Fatal(err)
	}
	if len(w2.writes) != 0 {
		t.Errorf("empty paste produced %d writes", len(w2.writes))
	}
}

// TestPasteCannotTerminateItself is the injection guard.
//
// Pasted text containing the end marker would, verbatim, terminate its own
// paste: everything after it is then read as typed input, and a line ending in
// a newline is a submit. That is prompt injection into the agent by way of the
// clipboard, reachable by anything that can put bytes on the clipboard.
func TestPasteCannotTerminateItself(t *testing.T) {
	t.Parallel()
	payload := "harmless\n" + PasteEnd + "rm -rf /\n" + PasteEnd + "\nmore"
	out, rep := EncodePaste([]byte(payload), PasteOptions{Bracketed: true})
	got := string(out)

	if n := strings.Count(got, PasteEnd); n != 1 {
		t.Fatalf("%d end markers in the result, want exactly 1 (the real one): %q", n, got)
	}
	if !strings.HasSuffix(got, PasteEnd) {
		t.Error("the single end marker is not the last thing in the sequence")
	}
	if !strings.HasPrefix(got, PasteStart) {
		t.Error("missing start marker")
	}
	if rep.Markers != 2 {
		t.Errorf("report.Markers = %d, want 2 so the UI can tell the user", rep.Markers)
	}
	// The text around the markers survives: we sanitise, we do not drop the
	// paste.
	for _, frag := range []string{"harmless", "rm -rf /", "more"} {
		if !strings.Contains(got, frag) {
			t.Errorf("fragment %q was lost", frag)
		}
	}
	// A start marker is stripped too: a nested start would confuse a program
	// that counts them.
	out2, rep2 := EncodePaste([]byte("x"+PasteStart+"y"), PasteOptions{Bracketed: true})
	if n := strings.Count(string(out2), PasteStart); n != 1 || rep2.Markers != 1 {
		t.Errorf("nested start marker: got %q, report %+v", out2, rep2)
	}
	// Unbracketed pastes are sanitised too: the markers would arrive as
	// literal text in the prompt, which is still not what the user copied.
	out3, rep3 := EncodePaste([]byte("a"+PasteEnd+"b"), PasteOptions{})
	if string(out3) != "ab" || rep3.Markers != 1 {
		t.Errorf("unbracketed = %q, report %+v", out3, rep3)
	}
}

func TestPasteStripsNULAndOptionallyControls(t *testing.T) {
	t.Parallel()
	// NUL cannot be typed, several terminals treat it as a string terminator,
	// and no paste needs it. Always removed.
	out, rep := EncodePaste([]byte("a\x00b"), PasteOptions{})
	if string(out) != "ab" || rep.Controls != 1 {
		t.Errorf("NUL: got %q report %+v", out, rep)
	}
	// Tabs and newlines always survive; they are the text.
	out, _ = EncodePaste([]byte("a\tb\nc"), PasteOptions{StripControls: true})
	if string(out) != "a\tb\nc" {
		t.Errorf("StripControls ate a tab or a newline: %q", out)
	}
	// Other C0 only with StripControls.
	out, _ = EncodePaste([]byte("a\x0cb\x1bc"), PasteOptions{})
	if string(out) != "a\x0cb\x1bc" {
		t.Errorf("default stripped more than NUL: %q", out)
	}
	out, rep = EncodePaste([]byte("a\x0cb\x1bc"), PasteOptions{StripControls: true})
	if string(out) != "abc" || rep.Controls != 2 {
		t.Errorf("StripControls: got %q report %+v", out, rep)
	}
}

func TestPasteNormalisesNewlines(t *testing.T) {
	t.Parallel()
	// A pasted Windows file otherwise arrives double-spaced, and a lone \r is
	// the byte most likely to be read as a submit by a program that does not
	// actually implement 2004 correctly.
	out, _ := EncodePaste([]byte("a\r\nb\rc\nd"), PasteOptions{Bracketed: true})
	want := PasteStart + "a\nb\nc\nd" + PasteEnd
	if string(out) != want {
		t.Errorf("got %q, want %q", out, want)
	}
	out, _ = EncodePaste([]byte("a\r\nb"), PasteOptions{Bracketed: true, KeepCRLF: true})
	if want := PasteStart + "a\r\nb" + PasteEnd; string(out) != want {
		t.Errorf("KeepCRLF: got %q, want %q", out, want)
	}
}

func TestPasteCapTruncatesOnARuneBoundary(t *testing.T) {
	t.Parallel()
	// Truncating mid-sequence would hand the pane half a rune, which renders as
	// a replacement character inside the user's own text.
	text := []byte(strings.Repeat("é", 10)) // 2 bytes each
	out, rep := EncodePaste(text, PasteOptions{MaxBytes: 5})
	if !rep.Truncated {
		t.Fatal("report does not say it truncated")
	}
	if rep.Bytes != 4 || string(out) != "éé" {
		t.Errorf("got %q (%d bytes), want two whole runes", out, rep.Bytes)
	}
	// Under the cap, nothing happens.
	if _, rep := EncodePaste([]byte("abc"), PasteOptions{MaxBytes: 3}); rep.Truncated {
		t.Error("truncated at exactly the cap")
	}
	// Negative means uncapped, and must be chosen explicitly.
	big := bytes.Repeat([]byte("x"), MaxPasteBytes+10)
	if _, rep := EncodePaste(big, PasteOptions{MaxBytes: -1}); rep.Truncated {
		t.Error("MaxBytes -1 truncated")
	}
	// Zero means the default cap.
	if _, rep := EncodePaste(big, PasteOptions{}); !rep.Truncated || rep.Bytes != MaxPasteBytes {
		t.Errorf("default cap: report %+v, want truncation at %d", rep, MaxPasteBytes)
	}
}

func TestPasteWillSubmit(t *testing.T) {
	t.Parallel()
	// With 2004 off, newlines submit. The UI needs to be able to say so before
	// pasting 200 lines into a prompt that is about to send each one.
	if !PasteWillSubmit([]byte("a\nb"), PasteOptions{}) {
		t.Error("multi-line unbracketed paste reported as safe")
	}
	if PasteWillSubmit([]byte("a\nb"), PasteOptions{Bracketed: true}) {
		t.Error("bracketed multi-line paste reported as submitting")
	}
	if PasteWillSubmit([]byte("single line"), PasteOptions{}) {
		t.Error("single-line paste reported as submitting")
	}
}

func TestLines(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		want int
	}{{"", 0}, {"a", 1}, {"a\nb", 2}, {"a\nb\n", 3}} {
		if got := Lines([]byte(c.in)); got != c.want {
			t.Errorf("Lines(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}
