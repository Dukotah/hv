package input

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestOSC52SetRoundTrip(t *testing.T) {
	t.Parallel()
	// Source: xterm ctlseqs, OSC 52 — "manipulate selection data":
	// OSC 52 ; <selection> ; <base64> ST.
	data := []byte("hello\nworld")
	got, err := EncodeOSC52Set(data, ClipboardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString(data) + "\x1b\\"
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	sel, back, query, err := DecodeOSC52(got)
	if err != nil {
		t.Fatal(err)
	}
	if query {
		t.Error("a set decoded as a query")
	}
	if sel != ClipboardSystem {
		t.Errorf("selection = %q, want %q", sel, ClipboardSystem)
	}
	if !bytes.Equal(back, data) {
		t.Errorf("payload = %q, want %q", back, data)
	}
}

func TestOSC52Selections(t *testing.T) {
	t.Parallel()
	for _, sel := range []string{ClipboardSystem, ClipboardPrimary, ClipboardSecondary, ClipboardSelect, "0", "7"} {
		out, err := EncodeOSC52Set([]byte("x"), ClipboardOptions{Selection: sel})
		if err != nil {
			t.Fatalf("selection %q: %v", sel, err)
		}
		if !strings.HasPrefix(string(out), "\x1b]52;"+sel+";") {
			t.Errorf("selection %q produced %q", sel, out)
		}
		gotSel, _, _, err := DecodeOSC52(out)
		if err != nil || gotSel != sel {
			t.Errorf("round-trip selection %q: got %q err %v", sel, gotSel, err)
		}
	}
	for _, bad := range []string{"z", "cp", "8", "-"} {
		if _, err := EncodeOSC52Set(nil, ClipboardOptions{Selection: bad}); !errors.Is(err, ErrClipboardSelection) {
			t.Errorf("selection %q: err = %v, want ErrClipboardSelection", bad, err)
		}
	}
}

func TestOSC52BELTerminator(t *testing.T) {
	t.Parallel()
	// Both terminators are legal; ST is correct and the default, BEL exists for
	// the terminals that only ever implemented BEL.
	out, err := EncodeOSC52Set([]byte("x"), ClipboardOptions{BEL: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(out), "\x07") {
		t.Errorf("BEL option produced %q", out)
	}
	if _, _, _, err := DecodeOSC52(out); err != nil {
		t.Errorf("BEL-terminated sequence did not decode: %v", err)
	}
}

// TestOSC52RefusesUnboundedPayloads is the documented refusal.
//
// OSC 52 is a clipboard WRITE primitive reachable by anything that can put
// bytes on a pane's output stream — the agent, or whatever the agent just ran.
// The roadmap's mitigation is a cap, an opt-out, and no read-back by default.
// hv refuses over the cap rather than truncating: a silently truncated
// clipboard is worse than one that did not change, because the user pastes half
// of what they copied and finds out later.
func TestOSC52RefusesUnboundedPayloads(t *testing.T) {
	t.Parallel()
	big := bytes.Repeat([]byte("x"), MaxClipboardBytes+1)
	_, err := EncodeOSC52Set(big, ClipboardOptions{})
	if !errors.Is(err, ErrClipboardTooLarge) {
		t.Fatalf("err = %v, want ErrClipboardTooLarge", err)
	}
	if !strings.Contains(err.Error(), "65537") {
		t.Errorf("the refusal should say how big it was: %v", err)
	}
	// Exactly at the cap is allowed.
	if _, err := EncodeOSC52Set(big[:MaxClipboardBytes], ClipboardOptions{}); err != nil {
		t.Errorf("payload exactly at the cap refused: %v", err)
	}
	// A smaller explicit cap is honoured.
	if _, err := EncodeOSC52Set([]byte("abcd"), ClipboardOptions{MaxBytes: 3}); !errors.Is(err, ErrClipboardTooLarge) {
		t.Errorf("explicit cap not applied: %v", err)
	}
	// The opt-out exists, and it has to be asked for.
	if _, err := EncodeOSC52Set(big, ClipboardOptions{MaxBytes: -1}); err != nil {
		t.Errorf("explicit uncapped write refused: %v", err)
	}
}

func TestOSC52QueryIsOptIn(t *testing.T) {
	t.Parallel()
	// A query makes the terminal send the user's clipboard INTO the pane, where
	// the agent reads it. Off by default per the roadmap's "no read-back by
	// default".
	if _, err := EncodeOSC52Query(ClipboardOptions{}); err == nil {
		t.Fatal("a clipboard read was encoded without AllowRead")
	}
	out, err := EncodeOSC52Query(ClipboardOptions{AllowRead: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := "\x1b]52;c;?\x1b\\"; string(out) != want {
		t.Fatalf("got %q, want %q", out, want)
	}
	sel, data, query, err := DecodeOSC52(out)
	if err != nil {
		t.Fatal(err)
	}
	if !query || sel != ClipboardSystem || data != nil {
		t.Errorf("decoded query: sel=%q data=%q query=%v", sel, data, query)
	}
}

// TestAcceptOSC52RefusesPaneReads is the trust direction that matters.
//
// AllowRead governs hv asking the USER's terminal for the clipboard on the
// user's behalf. It does not govern the agent asking hv for it. Conflating the
// two would hand the clipboard to whatever the agent ran, so an inbound query
// is refused unconditionally.
func TestAcceptOSC52RefusesPaneReads(t *testing.T) {
	t.Parallel()
	query, err := EncodeOSC52Query(ClipboardOptions{AllowRead: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := AcceptOSC52(query, ClipboardOptions{AllowRead: true}); err == nil {
		t.Fatal("an inbound clipboard read was accepted even with AllowRead set")
	}

	// An inbound set is accepted, and capped.
	set, err := EncodeOSC52Set([]byte("from the pane"), ClipboardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sel, data, err := AcceptOSC52(set, ClipboardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sel != ClipboardSystem || string(data) != "from the pane" {
		t.Errorf("accepted sel=%q data=%q", sel, data)
	}
	if _, _, err := AcceptOSC52(set, ClipboardOptions{MaxBytes: 3}); !errors.Is(err, ErrClipboardTooLarge) {
		t.Errorf("inbound cap not applied: %v", err)
	}
}

func TestOSC52Clear(t *testing.T) {
	t.Parallel()
	// xterm documents an empty payload as clearing the selection.
	out, err := EncodeOSC52Clear(ClipboardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "\x1b]52;c;\x1b\\"; string(out) != want {
		t.Fatalf("got %q, want %q", out, want)
	}
	_, data, query, err := DecodeOSC52(out)
	if err != nil || query || len(data) != 0 {
		t.Errorf("clear decoded as data=%q query=%v err=%v", data, query, err)
	}
}

func TestDecodeOSC52Rejects(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"empty":            "",
		"wrong OSC":        "\x1b]7;c;aGk=\x1b\\",
		"unterminated":     "\x1b]52;c;aGk=",
		"no payload field": "\x1b]52;c\x1b\\",
		"bad base64":       "\x1b]52;c;!!!!\x1b\\",
	}
	for name, in := range cases {
		if _, _, _, err := DecodeOSC52([]byte(in)); err == nil {
			t.Errorf("%s: %q accepted", name, in)
		} else if !errors.Is(err, ErrOSC52Syntax) {
			t.Errorf("%s: err = %v, want ErrOSC52Syntax", name, err)
		}
	}
	// An empty selection field means s0 per xterm, not an error.
	sel, _, _, err := DecodeOSC52([]byte("\x1b]52;;aGk=\x1b\\"))
	if err != nil {
		t.Fatalf("empty selection: %v", err)
	}
	if sel != ClipboardSelect {
		t.Errorf("empty selection decoded as %q, want %q", sel, ClipboardSelect)
	}
}

func TestOSC52BinarySafe(t *testing.T) {
	t.Parallel()
	// base64 is the point: a clipboard can hold bytes that would otherwise
	// terminate the sequence.
	data := []byte{0x00, 0x07, 0x1b, '\\', 0xff, '\n'}
	out, err := EncodeOSC52Set(data, ClipboardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Exactly two ESCs: the OSC introducer and the ST terminator. Any third
	// one would be a payload byte that escaped base64.
	if n := bytes.Count(out, []byte{0x1b}); n != 2 {
		t.Errorf("%d ESC bytes in %q, want 2 (introducer + terminator)", n, out)
	}
	_, back, _, err := DecodeOSC52(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back, data) {
		t.Errorf("round-trip = %q, want %q", back, data)
	}
}
