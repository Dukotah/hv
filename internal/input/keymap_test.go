package input

import (
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

func TestDefaultKeymapBuilds(t *testing.T) {
	t.Parallel()
	// MustDefaultKeymap panics on a malformed table, and NewKeymap rejects
	// duplicate claims, so this test is also the "no two bindings claim the
	// same key in the same mode" assertion the roadmap asks for.
	km := MustDefaultKeymap()
	if km.Prefix != MustParseChord(DefaultPrefix) {
		t.Fatalf("prefix = %s, want %s", km.Prefix, DefaultPrefix)
	}
}

func TestNewKeymapRejectsDuplicateClaims(t *testing.T) {
	t.Parallel()
	_, err := NewKeymap("ctrl+]", []Binding{
		{Keys: []string{"x"}, Modes: InCommand, Act: ActClosePane, Desc: "close"},
		{Keys: []string{"x"}, Modes: InCommand, Act: ActZoom, Desc: "zoom"},
	})
	if err == nil {
		t.Fatal("duplicate claim accepted; silent shadowing is the one thing this must not allow")
	}
	if !strings.Contains(err.Error(), "pane.close") || !strings.Contains(err.Error(), "pane.zoom") {
		t.Errorf("error should name both bindings, got %v", err)
	}
	// The same key in DIFFERENT modes is not a duplicate: that is what modes
	// are for.
	if _, err := NewKeymap("ctrl+]", []Binding{
		{Keys: []string{"j"}, Modes: InCommand, Act: ActFocusDown, Desc: "focus down"},
		{Keys: []string{"j"}, Modes: InCopy, Act: ActScrollDown, Desc: "scroll down"},
	}); err != nil {
		t.Errorf("same key in two modes rejected: %v", err)
	}
}

func TestNewKeymapRejectsMalformedRows(t *testing.T) {
	t.Parallel()
	cases := map[string][]Binding{
		"no keys":  {{Modes: InCommand, Act: ActZoom}},
		"no modes": {{Keys: []string{"z"}, Act: ActZoom}},
		"bad key":  {{Keys: []string{"ctrl+"}, Modes: InCommand, Act: ActZoom}},
	}
	for name, bs := range cases {
		if _, err := NewKeymap("ctrl+]", bs); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
	if _, err := NewKeymap("alt+", nil); err == nil {
		t.Error("malformed prefix accepted")
	}
}

// TestPassthroughPassesEverythingButThePrefix is the design, asserted.
//
// An agent pane gets FULL PASSTHROUGH. hv claims one key. Anything else
// resolving to an action in passthrough mode is the tmux-tax bug this package
// exists to prevent, so the assertion is over a wide sweep of keys rather than
// a handful of examples.
func TestPassthroughPassesEverythingButThePrefix(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()

	names := []string{
		"a", "z", "A", "Z", "0", "9", "/", "?", "|", "%", "-", `"`, "[", "]", "x", "j", "k",
		KeyEnter, KeyTab, KeyEsc, KeySpace, KeyBackspace, KeyUp, KeyDown, KeyLeft, KeyRight,
		KeyHome, KeyEnd, KeyInsert, KeyDelete, KeyPgUp, KeyPgDown, "f1", "f5", "f12",
	}
	for _, n := range names {
		for mods := pane.Mods(0); mods <= 15; mods++ {
			c := newChord(n, mods)
			r := km.Resolve(ModePassthrough, c)
			if c == km.Prefix {
				if r.Action != ActEnterCommand || r.Next != ModeCommand || r.Pass {
					t.Errorf("prefix %s resolved to %+v", c, r)
				}
				continue
			}
			if !r.Pass || r.Action != ActNone {
				t.Errorf("%s in passthrough resolved to %+v; the agent must get it", c, r)
			}
			if r.Next != ModePassthrough {
				t.Errorf("%s in passthrough changed mode to %s", c, r.Next)
			}
		}
	}
}

func TestPassthroughClaimsExactlyOneKey(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	claims := km.PassthroughClaims()
	if len(claims) != 1 || claims[0] != km.Prefix {
		t.Fatalf("passthrough claims %v, want exactly [%s]", claims, km.Prefix)
	}
}

func TestPrefixTwiceSendsItToThePane(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	r := km.Resolve(ModeCommand, km.Prefix)
	if r.Action != ActSendPrefix || !r.Pass || r.Next != ModePassthrough {
		t.Fatalf("prefix in command mode = %+v, want send-literal and back to passthrough", r)
	}
	// And the bytes it sends are the prefix's own: ctrl+] is GS, 0x1d.
	if got := EncodeKey(km.Prefix.Event(), Caps{}); string(got) != "\x1d" {
		t.Errorf("prefix encodes to %q, want GS", got)
	}
}

func TestCommandModeIsOneKeystrokeDeep(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	cases := []struct {
		chord string
		act   Action
		next  Mode
		arg   int
	}{
		{"z", ActZoom, ModePassthrough, 0},
		{"x", ActClosePane, ModePassthrough, 0},
		{"|", ActSplitRight, ModePassthrough, 0},
		{"-", ActSplitDown, ModePassthrough, 0},
		{"h", ActFocusLeft, ModePassthrough, 0},
		{"left", ActFocusLeft, ModePassthrough, 0},
		{"3", ActFocusPane, ModePassthrough, 3},
		{"9", ActFocusPane, ModePassthrough, 9},
		{"d", ActDetach, ModePassthrough, 0},
		{"w", ActConsole, ModePassthrough, 0},
		{"?", ActHelp, ModePassthrough, 0},
		{"esc", ActCancel, ModePassthrough, 0},
		{"q", ActCancel, ModePassthrough, 0},
		// Resize repeats: it is the one action a user holds, and leaving after
		// each nudge would mean one prefix per column.
		{"ctrl+left", ActResizeLeft, ModeCommand, 0},
		{"ctrl+right", ActResizeRight, ModeCommand, 0},
		// Copy mode is entered, not fired.
		{"[", ActEnterCopy, ModeCopy, 0},
	}
	for _, c := range cases {
		r := km.Resolve(ModeCommand, MustParseChord(c.chord))
		if r.Action != c.act || r.Next != c.next || r.Arg != c.arg {
			t.Errorf("command %s = %+v, want act=%s next=%s arg=%d", c.chord, r, c.act, c.next, c.arg)
		}
		if r.Pass {
			t.Errorf("command %s passed to the pane; command-mode keys are hv's", c.chord)
		}
	}
}

func TestUnknownCommandKeyIsSwallowedNotPassed(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	r := km.Resolve(ModeCommand, MustParseChord("f7"))
	if r.Action != ActNone || r.Pass || r.Next != ModePassthrough {
		t.Fatalf("unknown command key = %+v, want dropped and back to passthrough", r)
	}
	// Passing it would deliver a key the user meant for hv to the agent one
	// keystroke late, which is how a "d" ends up in a prompt.
}

func TestCopyModePersists(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	for _, c := range []struct {
		chord string
		act   Action
		next  Mode
	}{
		{"j", ActScrollDown, ModeCopy},
		{"k", ActScrollUp, ModeCopy},
		{"pgup", ActScrollPageUp, ModeCopy},
		{"ctrl+b", ActScrollPageUp, ModeCopy},
		{"g", ActScrollTop, ModeCopy},
		{"G", ActScrollBottom, ModeCopy},
		{"v", ActSelectStart, ModeCopy},
		{"y", ActCopySelection, ModePassthrough},
		{"q", ActCancel, ModePassthrough},
		{"esc", ActCancel, ModePassthrough},
	} {
		r := km.Resolve(ModeCopy, MustParseChord(c.chord))
		if r.Action != c.act || r.Next != c.next {
			t.Errorf("copy %s = %+v, want act=%s next=%s", c.chord, r, c.act, c.next)
		}
	}
	// An unclaimed key in copy mode stays in copy mode: scrolling must not be
	// cancelled by a stray keystroke.
	if r := km.Resolve(ModeCopy, MustParseChord("f7")); r.Next != ModeCopy || r.Pass {
		t.Errorf("stray key in copy mode = %+v, want swallowed and still in copy mode", r)
	}
}

func TestResolveKeyIgnoresReleases(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	ev := km.Prefix.Event()
	ev.Press = false
	r := km.ResolveKey(ModePassthrough, ev)
	if r.Action != ActNone || !r.Pass || r.Next != ModePassthrough {
		t.Fatalf("prefix release = %+v, want a pass with no mode change", r)
	}
	ev.Press = true
	if r := km.ResolveKey(ModePassthrough, ev); r.Action != ActEnterCommand {
		t.Fatalf("prefix press = %+v, want command mode", r)
	}
}

// TestHelpMatchesResolution is the anti-drift assertion: the help view is
// generated from the binding table, and every row it prints resolves to the
// action it claims. A help screen that lies about the keys is worse than no
// help screen.
func TestHelpMatchesResolution(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()

	for _, m := range []Mode{ModeCommand, ModeCopy} {
		rows := km.HelpRows(m)
		if len(rows) == 0 {
			t.Fatalf("%s mode help is empty", m)
		}
		listed := map[string]bool{}
		for _, r := range rows {
			listed[r.Desc] = true
			if r.Keys == "" || r.Desc == "" {
				t.Errorf("%s mode help row %+v is incomplete", m, r)
			}
		}
		// Every described binding in this mode appears exactly once.
		for _, b := range km.Bindings() {
			if !b.Modes.Has(m) || b.Desc == "" {
				continue
			}
			if !listed[b.Desc] {
				t.Errorf("%s mode: binding %q is not in the help view", m, b.Act)
			}
			// And each of its keys really does resolve to it.
			for _, ks := range b.Keys {
				r := km.Resolve(m, MustParseChord(ks))
				if r.Action != b.Act {
					t.Errorf("%s mode: help lists %s for %q but it resolves to %q",
						m, ks, b.Act, r.Action)
				}
			}
		}
	}

	// Passthrough's help is one row and says the truth about the other keys.
	rows := km.HelpRows(ModePassthrough)
	if len(rows) != 1 {
		t.Fatalf("passthrough help has %d rows, want 1", len(rows))
	}
	if !strings.Contains(rows[0].Desc, "straight to the pane") {
		t.Errorf("passthrough help does not state the passthrough default: %q", rows[0].Desc)
	}
}

func TestHelpLinesAreAlignedPlainText(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	lines := km.HelpLines(ModeCommand)
	if len(lines) == 0 {
		t.Fatal("no help lines")
	}
	for _, l := range lines {
		if strings.ContainsRune(l, 0x1b) {
			t.Errorf("help line carries an escape sequence: %q", l)
		}
	}
}

func TestModeHelpers(t *testing.T) {
	t.Parallel()
	if !ModePassthrough.PassesUnclaimed() {
		t.Error("passthrough must pass unclaimed keys; that is what it is")
	}
	if ModeCommand.PassesUnclaimed() || ModeCopy.PassesUnclaimed() {
		t.Error("command and copy modes must not pass unclaimed keys")
	}
	if got := InAll.Modes(); len(got) != 3 {
		t.Errorf("InAll.Modes() = %v", got)
	}
	if Mode(99).String() != "mode(99)" {
		t.Errorf("unknown mode prints %q", Mode(99).String())
	}
}

func TestActionsAreListed(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	acts := km.Actions()
	want := map[Action]bool{ActEnterCommand: true, ActSendPrefix: true, ActZoom: true, ActCopySelection: true}
	for a := range want {
		found := false
		for _, g := range acts {
			if g == a {
				found = true
			}
		}
		if !found {
			t.Errorf("Actions() is missing %q", a)
		}
	}
	for i := 1; i < len(acts); i++ {
		if acts[i-1] > acts[i] {
			t.Fatalf("Actions() is not sorted: %v", acts)
		}
	}
}

func TestBindingsIsACopy(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	bs := km.Bindings()
	bs[0].Act = "mutated"
	if km.Resolve(ModeCommand, MustParseChord("?")).Action != ActHelp {
		t.Fatal("mutating the result of Bindings() changed resolution")
	}
}

func TestWorkspaceKeyInCommandMode(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	r := km.Resolve(ModeCommand, MustParseChord("t"))
	if r.Action != ActWorkspaces || r.Pass || r.Next != ModePassthrough {
		t.Fatalf("command t = %+v, want act=%s pass=false next=passthrough", r, ActWorkspaces)
	}
	// In passthrough, t still goes straight to the agent.
	pr := km.Resolve(ModePassthrough, MustParseChord("t"))
	if !pr.Pass || pr.Action != ActNone {
		t.Fatalf("passthrough t = %+v, want passed to agent", pr)
	}
	found := false
	for _, row := range km.HelpRows(ModeCommand) {
		if row.Keys == "t" && strings.Contains(row.Desc, "workspace") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("command help rows do not document t for workspaces: %+v", km.HelpRows(ModeCommand))
	}
}
