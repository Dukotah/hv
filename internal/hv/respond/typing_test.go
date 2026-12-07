package respond

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/pane"
	"tuios.dev/harness"
)

// SAFETY: as in screens_test.go — every manifest here is written into
// t.TempDir(), every screen is a literal, and every input path is a fake or a
// pane.VT with no child process. Nothing reaches a real agent.

// manifestFor writes a one-rule user manifest and loads a registry over it.
// The caller supplies the [answers] and [input] blocks, which is the whole
// point: these tests are about hv obeying a manifest's own input contract.
func manifestFor(t *testing.T, id, answers, input string) *harness.Registry {
	t.Helper()
	dir := t.TempDir()
	toml := fmt.Sprintf(`schema_version = 1
id             = %q
display_name   = "Test"
priority       = 10

[detect]
comm = ["testagent"]

[screen]
enabled   = true
fold_case = true
lines     = 30

[[screen.rule]]
state    = "needs_input"
priority = 30
kind     = "approval"
message  = "Asks."
all      = ["do you want to proceed?"]

[screen.rule.answers]
%s

[[screen.rule]]
state    = "idle"
priority = 5
message  = "Waits at its prompt."
region   = "prompt_box"
regex    = ['^\s*>']

[prompt_box]
region = "prompt_box"
empty  = ['\A[\s]*(?:>[\s]*)?\z']
source = "hv test manifest"

[input]
%s
source = "hv test manifest"
`, id, answers, input)
	if err := os.WriteFile(filepath.Join(dir, id+".toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, errs := harness.Load(dir)
	for _, e := range errs {
		t.Fatalf("test manifest did not load: %v", e)
	}
	if reg.Lookup(id) == nil {
		t.Fatalf("manifest %s loaded but is not in the registry", id)
	}
	return reg
}

func sessionOn(id string) fleet.Session {
	s := claudeSession()
	s.Harness = id
	return s
}

func idleScreen() []string {
	return []string{"⏺ done", "", "──────────", ">", "──────────"}
}

// ---------------------------------------------------------------------------
// A two-digit option is listed and refused, never mistyped.
// ---------------------------------------------------------------------------

func elevenOptionScreen() []string {
	lines := []string{"Do you want to proceed?", ""}
	for i := 1; i <= 11; i++ {
		lines = append(lines, fmt.Sprintf("  %d. option number %d", i, i))
	}
	return lines
}

func TestChooseIsNotOfferedForATwoDigitOption(t *testing.T) {
	// A menu acts on the first digit it receives, so "10" typed as 1 then 0
	// selects option 1 — an answer the human did not pick. hv lists the option
	// and offers no way to send it.
	reg := manifestFor(t, "manyopt", `choose = "digit"`, `submit = "cr"`)
	p := &Peeker{Registry: reg, Screen: screenFunc(elevenOptionScreen())}
	peek := mustPeek(t, p, sessionOn("manyopt"))

	if len(peek.Options) != 11 {
		t.Fatalf("Options = %d, want all 11 listed so a human can still read them", len(peek.Options))
	}
	for _, o := range peek.Answers {
		if o.Action != harness.ActionChoose {
			continue
		}
		if o.Option > maxDigitOption {
			t.Fatalf("offered choose %d (%q): hv must not type a two-digit answer", o.Option, o.Label)
		}
		if len(o.Keys) != 1 {
			t.Fatalf("choose %d sends %v, want exactly one digit key", o.Option, o.Keys)
		}
	}
	if n := len(peek.Answers); n != maxDigitOption {
		t.Fatalf("%d choose answers, want %d (options 1 to %d)", n, maxDigitOption, maxDigitOption)
	}
	if !strings.Contains(peek.Reason, "two-digit") {
		t.Fatalf("Reason = %q, want it to say why the high options cannot be answered", peek.Reason)
	}

	f, pf := fakePane()
	r := &Responder{Peeker: p, Pane: pf}
	_, err := r.Respond(context.Background(), sessionOn("manyopt"), Choice{Action: harness.ActionChoose, Option: 10, Token: peek.Token})
	if !errors.Is(err, ErrNotOffered) {
		t.Fatalf("Respond(choose 10) = %v, want ErrNotOffered", err)
	}
	if len(f.Keys) != 0 || len(f.Pastes) != 0 {
		t.Fatalf("typed something for a refused option: keys %v pastes %q", f.Keys, f.Pastes)
	}
}

func TestDigitKeysRefusesWhatAMenuWouldMisread(t *testing.T) {
	for _, n := range []int{-1, 0, 10, 11, 99} {
		if keys, ok := digitKeys(n); ok {
			t.Errorf("digitKeys(%d) = %v, true; want a refusal", n, keys)
		}
	}
	for n := 1; n <= 9; n++ {
		keys, ok := digitKeys(n)
		if !ok || len(keys) != 1 || keys[0] != fmt.Sprint(n) {
			t.Errorf("digitKeys(%d) = %v, %v", n, keys, ok)
		}
	}
}

// ---------------------------------------------------------------------------
// focus_before_submit: refuse rather than leave text unsubmitted.
// ---------------------------------------------------------------------------

// focusTypist is a Typist that can send a focus report, as a Phase 2b backend
// with SendFocus would be.
type focusTypist struct {
	*pane.Fake
	ops []string
}

func (f *focusTypist) SendFocus(in bool) error {
	f.ops = append(f.ops, fmt.Sprintf("focus:%v", in))
	return nil
}

func (f *focusTypist) Paste(text []byte) error {
	f.ops = append(f.ops, "paste:"+string(text))
	return f.Fake.Paste(text)
}

func (f *focusTypist) SendKey(k pane.KeyEvent) error {
	name := k.Code
	if name == "" {
		name = k.Text
	}
	f.ops = append(f.ops, "key:"+name)
	return f.Fake.SendKey(k)
}

const focusManifest = `submit              = "cr"
bracketed_paste     = true
focus_before_submit = true`

func TestDeliverRefusesAHarnessThatNeedsFocusWhenThePaneCannotSendOne(t *testing.T) {
	// copilot's bundled manifest sets focus_before_submit, and such a harness
	// ignores a submit while it believes it is unfocused. Pasting anyway would
	// leave the text sitting in its input box, and the NEXT pass would read
	// that draft as "not at rest" and wedge the queue for ever. So hv refuses,
	// and the message stays pending.
	reg := manifestFor(t, "needsfocus", `choose = "digit"`, focusManifest)
	q := testQueue(t)
	sess := sessionOn("needsfocus")
	key := QueueKey(sess)
	if _, err := q.Add(key, "ship it", ""); err != nil {
		t.Fatal(err)
	}
	f, pf := fakePane()
	d := &Deliverer{Queue: q, Peeker: &Peeker{Registry: reg, Screen: screenFunc(idleScreen())}, Pane: pf}

	got, err := d.Deliver(context.Background(), sess)
	if !errors.Is(err, ErrNeedsFocus) {
		t.Fatalf("Deliver = %+v, %v; want ErrNeedsFocus", got, err)
	}
	if got.Delivered || len(f.Pastes) != 0 || len(f.Keys) != 0 {
		t.Fatalf("typed into a harness that would never submit it: %+v pastes %q", got, f.Pastes)
	}
	file, rerr := q.Read(key)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(file.Pending) != 1 {
		t.Fatalf("Pending = %d, want the message kept: a refusal must not consume it", len(file.Pending))
	}
	if file.Claimed != nil {
		t.Fatal("the message was claimed before the refusal, so it could never be retried")
	}
	if len(file.History) != 0 {
		t.Fatalf("History = %+v, want the refusal to settle nothing", file.History)
	}
}

func TestDeliverFocusesBeforeSubmitWhenThePaneCan(t *testing.T) {
	reg := manifestFor(t, "needsfocus", `choose = "digit"`, focusManifest)
	q := testQueue(t)
	sess := sessionOn("needsfocus")
	ft := &focusTypist{Fake: pane.NewFake(100, 30)}
	if _, err := q.Add(QueueKey(sess), "ship it", ""); err != nil {
		t.Fatal(err)
	}
	d := &Deliverer{
		Queue:  q,
		Peeker: &Peeker{Registry: reg, Screen: screenFunc(idleScreen())},
		Pane:   func(fleet.Session) (Typist, bool) { return ft, true },
	}
	got, err := d.Deliver(context.Background(), sess)
	if err != nil || !got.Delivered {
		t.Fatalf("Deliver = %+v, %v", got, err)
	}
	want := []string{"focus:true", "paste:ship it", "key:enter"}
	if strings.Join(ft.ops, "|") != strings.Join(want, "|") {
		t.Fatalf("ops = %v, want %v: the focus report must precede the text", ft.ops, want)
	}
}

// ---------------------------------------------------------------------------
// THE PERMANENT GATE, the other way round: a pane that has NOT enabled DECSET
// 2004 would turn a multi-line paste into one submit per line.
// ---------------------------------------------------------------------------

// unbracketedTypist reports a pane whose program never enabled bracketed paste.
type unbracketedTypist struct{ *pane.Fake }

func (unbracketedTypist) Modes() pane.Modes { return pane.Modes{BracketedPaste: false} }

type bracketedTypist struct{ *pane.Fake }

func (bracketedTypist) Modes() pane.Modes { return pane.Modes{BracketedPaste: true} }

func TestDeliverRefusesAMultiLineMessageAPaneWillNotBracket(t *testing.T) {
	reg := manifestFor(t, "plainpaste", `choose = "digit"`, "submit = \"cr\"\nbracketed_paste = true")
	sess := sessionOn("plainpaste")
	for _, tc := range []struct {
		name    string
		typist  Typist
		text    string
		wantErr error
	}{
		{"multi-line into an unbracketed pane", unbracketedTypist{pane.NewFake(100, 30)}, threeLines, ErrNoBracketedPaste},
		{"single line into an unbracketed pane is fine", unbracketedTypist{pane.NewFake(100, 30)}, "one line", nil},
		{"multi-line into a bracketed pane is fine", bracketedTypist{pane.NewFake(100, 30)}, threeLines, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := testQueue(t)
			key := QueueKey(sess)
			if _, err := q.Add(key, tc.text, ""); err != nil {
				t.Fatal(err)
			}
			typist := tc.typist
			d := &Deliverer{
				Queue:  q,
				Peeker: &Peeker{Registry: reg, Screen: screenFunc(idleScreen())},
				Pane:   func(fleet.Session) (Typist, bool) { return typist, true },
			}
			got, err := d.Deliver(context.Background(), sess)
			if tc.wantErr == nil {
				if err != nil || !got.Delivered {
					t.Fatalf("Deliver = %+v, %v", got, err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Deliver = %+v, %v; want %v", got, err, tc.wantErr)
			}
			file, _ := q.Read(key)
			if len(file.Pending) != 1 || file.Claimed != nil {
				t.Fatalf("queue = %+v, want the message still pending and unclaimed", file)
			}
		})
	}
}

func TestPasteGateRefusesWhenTheRealEmulatorHasNotEnabledBracketedPaste(t *testing.T) {
	// The gate the other way round. x/vt sends a paste UNBRACKETED when the
	// program has not switched DECSET 2004 on (vt.Emulator.Paste), so without
	// this refusal hv would reproduce zellij#3865 itself: three lines, three
	// carriage returns, three submits.
	v := pane.NewVT(100, 30, 100)
	defer v.Close()
	if v.Modes().BracketedPaste {
		t.Fatal("a fresh pane reports bracketed paste on; the fixture is wrong")
	}
	err := planFor(registry(t), "claude-code").typeInto(v, threeLines)
	if !errors.Is(err, ErrNoBracketedPaste) {
		t.Fatalf("typeInto = %v, want ErrNoBracketedPaste", err)
	}
}

// ---------------------------------------------------------------------------
// A manifest that forbids a bracketed paste.
// ---------------------------------------------------------------------------

func TestManifestThatForbidsBracketedPasteIsTypedNotPasted(t *testing.T) {
	reg := manifestFor(t, "nopaste", "text = true", "submit = \"lf\"\nbracketed_paste = false")
	plan := planFor(reg, "nopaste")
	if plan.bracketed {
		t.Fatal("plan says bracketed, but the manifest says bracketed_paste = false")
	}
	rec := &recordingTypist{}
	if err := plan.typeInto(rec, "a b"); err != nil {
		t.Fatalf("typeInto: %v", err)
	}
	want := []string{"key:a", "key:space", "key:b", "key:j"}
	if strings.Join(rec.ops, "|") != strings.Join(want, "|") {
		t.Fatalf("ops = %v, want %v (typed character by character, then Ctrl+J because submit = lf)", rec.ops, want)
	}
	if err := plan.typeInto(rec, threeLines); !errors.Is(err, ErrNoBracketedPaste) {
		t.Fatalf("multi-line into a no-paste harness = %v, want ErrNoBracketedPaste", err)
	}
}
