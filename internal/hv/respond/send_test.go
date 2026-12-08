package respond

import (
	"errors"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

func TestCheckText(t *testing.T) {
	ok := map[string]string{
		"hello":                 "hello",
		"line one\r\nline two":  "line one\nline two",
		"tabs\tok\n\n  \n":      "tabs\tok",
		"  leading kept":        "  leading kept",
		"carriage\rreturn only": "carriage\nreturn only",
	}
	for in, want := range ok {
		got, err := CheckText(in)
		if err != nil || got != want {
			t.Errorf("CheckText(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "  \n\t ", "esc\x1b[201~", "bell\a", "nul\x00", string([]byte{0xff, 0xfe})} {
		if _, err := CheckText(in); err == nil {
			t.Errorf("CheckText(%q) accepted text it must refuse", in)
		} else if !errors.Is(err, ErrEmpty) && !errors.Is(err, ErrUnsafeText) {
			t.Errorf("CheckText(%q) = %v, want ErrEmpty or ErrUnsafeText", in, err)
		}
	}
}

// TestTypeTextIsOnePasteThenOneSubmit: the exported path types exactly the way
// the Deliverer does, and -no-submit sends no key at all.
func TestTypeTextIsOnePasteThenOneSubmit(t *testing.T) {
	f := pane.NewFake(80, 24)
	if err := TypeText(nil, "", f, "a\nb", true); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if got := f.Pastes; len(got) != 1 || string(got[0]) != "a\nb" {
		t.Fatalf("pastes = %q, want exactly one multi-line paste", got)
	}
	if keys := f.Keys; len(keys) != 1 || keys[0].Code != "enter" {
		t.Fatalf("keys = %+v, want one enter", keys)
	}

	g := pane.NewFake(80, 24)
	if err := TypeText(nil, "", g, "draft", false); err != nil {
		t.Fatalf("TypeText no-submit: %v", err)
	}
	if len(g.Keys) != 0 || len(g.Pastes) != 1 {
		t.Fatalf("no-submit sent keys %+v and pastes %q", g.Keys, g.Pastes)
	}
	if !strings.Contains(string(g.Pastes[0]), "draft") {
		t.Fatalf("paste = %q", g.Pastes[0])
	}
}
