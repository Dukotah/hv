package input

import (
	"strings"
	"testing"
)

// TestDefaultKeymapShadowsNoAgentKeys is this lane's reason to exist.
//
// Every key hv claims is a key the agent inside the pane cannot see. tmux feels
// hostile inside a coding-agent TUI for exactly that reason. If this test ever
// fails, hv has started charging the agent for a binding, and the binding is
// wrong — not this test.
func TestDefaultKeymapShadowsNoAgentKeys(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	if cs := km.Conflicts(ClaudeCodeReserved()); len(cs) != 0 {
		t.Fatalf("the default keymap shadows keys the agent needs:\n%v", ConflictError(cs))
	}
}

// TestNamedAgentKeysReachThePane is the same assertion from the other end: not
// "no conflict is reported" but "the key actually arrives", resolved and
// encoded, for the five keys the roadmap names.
func TestNamedAgentKeysReachThePane(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	cases := []struct {
		chord string
		want  string
	}{
		{"ctrl+g", "\x07"},
		{"ctrl+c", "\x03"},
		{"ctrl+d", "\x04"},
		{"shift+tab", "\x1b[Z"},
		{"esc", "\x1b"},
	}
	for _, c := range cases {
		chord := MustParseChord(c.chord)
		r := km.Resolve(ModePassthrough, chord)
		if !r.Pass || r.Action != ActNone {
			t.Errorf("%s resolved to %+v; the agent must receive it", c.chord, r)
			continue
		}
		if got := string(EncodeKey(chord.Event(), Caps{})); got != c.want {
			t.Errorf("%s encodes to %q, want %q", c.chord, got, c.want)
		}
		if km.Shadows(chord) {
			t.Errorf("Shadows(%s) = true", c.chord)
		}
	}
}

func TestConflictsReportsAPassthroughBinding(t *testing.T) {
	t.Parallel()
	// A keymap that binds ctrl+c in passthrough is exactly the mistake. The
	// report must name the key, the action and what the user loses.
	km, err := NewKeymap("ctrl+]", []Binding{
		{Keys: []string{"ctrl+c"}, Modes: InPassthrough, Act: ActDetach, Desc: "detach"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cs := km.Conflicts(ClaudeCodeReserved())
	if len(cs) != 1 {
		t.Fatalf("got %d conflicts, want 1: %v", len(cs), cs)
	}
	if cs[0].Key != MustParseChord("ctrl+c") || cs[0].Action != ActDetach || cs[0].Mode != ModePassthrough {
		t.Fatalf("conflict = %+v", cs[0])
	}
	if !strings.Contains(cs[0].Why, "interrupt") {
		t.Errorf("conflict should say what the user loses, got %q", cs[0].Why)
	}
	err = ConflictError(cs)
	if err == nil || !strings.Contains(err.Error(), "ctrl+c") {
		t.Errorf("ConflictError = %v", err)
	}
	if !km.Shadows(MustParseChord("ctrl+c")) {
		t.Error("Shadows(ctrl+c) = false")
	}
	if got := km.PassthroughClaims(); len(got) != 2 {
		t.Errorf("PassthroughClaims = %v, want the prefix plus ctrl+c", got)
	}
}

func TestConflictsReportsABadPrefix(t *testing.T) {
	t.Parallel()
	// zellij unlocks with ctrl+g, which is Claude Code's open-in-editor key —
	// the one the Phase 0 paste spike watched appear in the hint line. Choosing
	// it here must be reported, because it breaks the exact workflow ADR-001's
	// gate was written to protect.
	km, err := NewKeymap("ctrl+g", DefaultBindings())
	if err != nil {
		t.Fatal(err)
	}
	cs := km.Conflicts(ClaudeCodeReserved())
	if len(cs) != 1 || cs[0].Action != ActEnterCommand {
		t.Fatalf("ctrl+g prefix produced %v, want one prefix conflict", cs)
	}
	if !strings.Contains(cs[0].Why, "editor") {
		t.Errorf("why = %q, want the open-in-editor reason", cs[0].Why)
	}
	// tmux's and screen's prefixes are readline keys, so they are reported too.
	for _, p := range []string{"ctrl+b", "ctrl+a"} {
		km, err := NewKeymap(p, DefaultBindings())
		if err != nil {
			t.Fatal(err)
		}
		if cs := km.Conflicts(ClaudeCodeReserved()); len(cs) == 0 {
			t.Errorf("prefix %s reported no conflict", p)
		}
	}
}

func TestCommandModeBindingsAreNotConflicts(t *testing.T) {
	t.Parallel()
	// The default keymap binds ctrl+b and ctrl+f in COPY mode, and esc and q in
	// command mode. None of those is a conflict: the user pressed the prefix one
	// keystroke ago, so the key is unambiguously hv's, and readline still sees
	// ctrl+b in the prompt. Reporting these would make the report useless — it
	// would list half of hv's keymap.
	km := MustDefaultKeymap()
	for _, s := range []string{"ctrl+b", "ctrl+f", "esc", "q", "enter"} {
		c := MustParseChord(s)
		if km.Shadows(c) {
			t.Errorf("Shadows(%s) = true, but it is only bound behind the prefix", s)
		}
	}
	if cs := km.Conflicts(ClaudeCodeReserved()); len(cs) != 0 {
		t.Fatalf("unexpected conflicts: %v", cs)
	}
}

func TestConflictErrorNilWhenClean(t *testing.T) {
	t.Parallel()
	if err := ConflictError(nil); err != nil {
		t.Errorf("ConflictError(nil) = %v, want nil", err)
	}
}

func TestReservedListCoversTheNamedFive(t *testing.T) {
	t.Parallel()
	// The roadmap names these five explicitly. If someone trims the reserved
	// list, the shadow test above silently gets weaker, so the list itself is
	// asserted.
	want := []string{"ctrl+g", "ctrl+c", "ctrl+d", "shift+tab", "esc"}
	have := map[Chord]bool{}
	for _, r := range ClaudeCodeReserved() {
		have[r.Key] = true
		if r.Why == "" {
			t.Errorf("reserved key %s has no reason; a bare 'taken' tells a user nothing", r.Key)
		}
	}
	for _, w := range want {
		if !have[MustParseChord(w)] {
			t.Errorf("ClaudeCodeReserved() is missing %s", w)
		}
	}
}
