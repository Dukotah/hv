package respond

import (
	"context"
	"reflect"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
)

// Issue #37: Claude Code 2.1.354's folder-trust dialog, as measured, is a menu
// with no numbers and the cursor on "No, exit". It is blocked, and the only
// thing a choose-by-number could do with it is refuse.
func TestTrustDialogIsACursorMenu(t *testing.T) {
	lines := screen(t, "trust-folder-2.1.354")
	sess := claudeSession()
	pk, err := peekerOn(t, lines).Peek(context.Background(), sess)
	if err != nil {
		t.Fatal(err)
	}
	if !pk.Blocked || pk.Source != SourceScreen {
		t.Fatalf("Peek = %+v, want a blocked screen reading", pk)
	}
	if len(pk.Options) != 0 {
		t.Fatalf("Options = %+v, want none: nothing on this screen is numbered", pk.Options)
	}
	if _, ok := pk.Offer("choose", 2); ok {
		t.Fatal("choose 2 is offered on a menu with no numbers")
	}

	got := CursorMenu(pk.Lines)
	want := []Option{{Number: 1, Label: "No, exit", Selected: true}, {Number: 2, Label: "Yes, I trust this folder"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CursorMenu = %+v, want %+v (from lines %q)", got, want, pk.Lines)
	}
	yes, ok := FindOption(got, "yes, i trust this folder")
	if !ok {
		t.Fatal("FindOption missed the label, case aside")
	}
	if keys, ok := MenuMoves(got, yes); !ok || !reflect.DeepEqual(keys, []string{"down"}) {
		t.Fatalf("MenuMoves = %v %v, want one down", keys, ok)
	}
	no, _ := FindOption(got, "No, exit")
	if keys, ok := MenuMoves(got, no); !ok || len(keys) != 0 {
		t.Fatalf("MenuMoves to the cursor's own option = %v %v, want none", keys, ok)
	}
}

// A label is named whole: a prefix is not an option.
func TestFindOptionWantsTheWholeLabel(t *testing.T) {
	opts := []Option{{Number: 1, Label: "No, exit", Selected: true}, {Number: 2, Label: "Yes, I trust this folder"}}
	for _, l := range []string{"Yes", "yes, i trust", "", "  "} {
		if o, ok := FindOption(opts, l); ok {
			t.Errorf("FindOption(%q) = %+v, want no match", l, o)
		}
	}
}

func TestCursorMenuRefusesWhatIsNotAMenu(t *testing.T) {
	cases := map[string][]string{
		"the idle prompt box":   screen(t, "idle"),
		"a typed draft":         screen(t, "idle-typed"),
		"a numbered menu":       screen(t, "permission"),
		"two cursors":           {" ❯ a", " ❯ b"},
		"no cursor":             {"   a", "   b"},
		"ragged columns":        {" ❯ a", "      b"},
		"a lone marked line":    {" ❯ only"},
		"a multi-line draft":    {"❯ first line", "second line"},
		"a numbered cursor run": {" ❯ 1. Yes", "   2. No"},
	}
	for name, lines := range cases {
		if got := CursorMenu(lines); got != nil {
			t.Errorf("%s: CursorMenu = %+v, want nil", name, got)
		}
	}
}

// The menu nearest the bottom is the one being asked.
func TestCursorMenuTakesTheLastRun(t *testing.T) {
	got := CursorMenu([]string{" ❯ old", "   older", "", "question?", "", " ❯ No", "   Yes"})
	if len(got) != 2 || got[0].Label != "No" || got[1].Label != "Yes" {
		t.Fatalf("CursorMenu = %+v", got)
	}
}

func TestTrustDialogStateIsNeedsInput(t *testing.T) {
	st, _, ok := registry(t).Classify("claude-code", screen(t, "trust-folder-2.1.354"))
	if !ok || mapState(st) != fleet.StateNeedsInput {
		t.Fatalf("Classify = %q %v, want needs_input", st, ok)
	}
}
