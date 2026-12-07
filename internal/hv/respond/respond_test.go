package respond

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/pane"
	"tuios.dev/harness"
)

func responderOn(t *testing.T, lines []string) (*Responder, *pane.Fake) {
	t.Helper()
	f, pf := fakePane()
	return &Responder{Peeker: peekerOn(t, lines), Pane: pf}, f
}

// keyNames is what a Fake was told to press, as the names hv sent.
func keyNames(f *pane.Fake) []string {
	out := make([]string, 0, len(f.Keys))
	for _, k := range f.Keys {
		if k.Code != "" {
			out = append(out, k.Code)
			continue
		}
		out = append(out, k.Text)
	}
	return out
}

func TestRespondApprovePressesTheOptionsNumber(t *testing.T) {
	r, f := responderOn(t, screen(t, "permission"))
	peek := mustPeek(t, r.Peeker, claudeSession())

	res, err := r.Respond(context.Background(), claudeSession(), Choice{Action: harness.ActionApprove, Token: peek.Token})
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if got := keyNames(f); len(got) != 1 || got[0] != "1" {
		t.Fatalf("keys = %v, want the digit of option 1", got)
	}
	if len(f.Pastes) != 0 {
		t.Errorf("Pastes = %q; a menu answer is a key press, not a paste", f.Pastes)
	}
	if res.Offer.Option != 1 || res.Peek.Token != peek.Token {
		t.Errorf("Result = %+v, want the fresh peek and option 1", res)
	}
}

func TestRespondDenySendsEscape(t *testing.T) {
	r, f := responderOn(t, screen(t, "permission"))
	peek := mustPeek(t, r.Peeker, claudeSession())
	if _, err := r.Respond(context.Background(), claudeSession(), Choice{Action: harness.ActionDeny, Token: peek.Token}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if got := keyNames(f); len(got) != 1 || got[0] != "esc" {
		t.Fatalf("keys = %v, want esc", got)
	}
}

func TestRespondChooseSendsOnlyTheOfferedOption(t *testing.T) {
	r, f := responderOn(t, screen(t, "permission"))
	peek := mustPeek(t, r.Peeker, claudeSession())
	if _, err := r.Respond(context.Background(), claudeSession(), Choice{Action: harness.ActionChoose, Option: 3, Token: peek.Token}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if got := keyNames(f); len(got) != 1 || got[0] != "3" {
		t.Fatalf("keys = %v, want 3", got)
	}
}

// TestRespondRefusesWhatPeekDidNotOffer is the safety boundary. Each of these
// would be a keystroke into an agent's approval prompt that the human never
// saw, so each must be a refusal and must type NOTHING.
func TestRespondRefusesWhatPeekDidNotOffer(t *testing.T) {
	cases := []struct {
		name   string
		screen string
		choice Choice
		want   error
	}{
		{
			name: "an option that is not on the screen", screen: "permission",
			choice: Choice{Action: harness.ActionChoose, Option: 9}, want: ErrNotOffered,
		},
		{
			name: "approve_always on a two-option menu", screen: "permission-two-option",
			choice: Choice{Action: harness.ActionApproveAlways}, want: ErrNotOffered,
		},
		{
			name: "approve on a plan menu that offers none", screen: "plan-mode",
			choice: Choice{Action: harness.ActionApprove}, want: ErrNotOffered,
		},
		{
			name: "an action harness does not define", screen: "permission",
			choice: Choice{Action: "rm -rf /"}, want: ErrNotOffered,
		},
		{
			name: "text where no rule takes words", screen: "permission",
			choice: Choice{Action: harness.ActionText, Text: "do it differently"}, want: ErrNotOffered,
		},
		{
			name: "any answer on an idle agent", screen: "idle",
			choice: Choice{Action: harness.ActionApprove}, want: ErrNotBlocked,
		},
		{
			name: "any answer on a usage limit", screen: "limit",
			choice: Choice{Action: harness.ActionApprove}, want: ErrNoAnswers,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, f := responderOn(t, screen(t, tc.screen))
			sess := claudeSession()
			if tc.screen == "idle" {
				sess.State = fleet.StateIdle
			}
			_, err := r.Respond(context.Background(), sess, tc.choice)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(f.Keys) != 0 || len(f.Pastes) != 0 {
				t.Fatalf("a refused answer still typed: keys %v, pastes %q", f.Keys, f.Pastes)
			}
			if err != nil && !strings.Contains(err.Error(), "respond") {
				t.Errorf("err = %q, want it to name the package and the reason", err)
			}
		})
	}
}

func TestRespondRefusesAStalePeek(t *testing.T) {
	// The human read a permission menu; by the time they answered, the agent
	// had moved on to a different one. "1" means something else now.
	f, pf := fakePane()
	p := &Peeker{Registry: registry(t), Screen: shiftingScreen(screen(t, "permission"), screen(t, "plan-mode"))}
	r := &Responder{Peeker: p, Pane: pf}

	peek := mustPeek(t, p, claudeSession()) // consumes the first screen
	_, err := r.Respond(context.Background(), claudeSession(), Choice{Action: harness.ActionChoose, Option: 1, Token: peek.Token})
	if !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v, want ErrStale", err)
	}
	if len(f.Keys) != 0 {
		t.Fatalf("a stale answer still typed %v", f.Keys)
	}
	if !strings.Contains(err.Error(), peek.Token) {
		t.Errorf("err = %q, want it to quote both tokens", err)
	}
}

func TestRespondRequireTokenRefusesAnAnswerFromNowhere(t *testing.T) {
	r, f := responderOn(t, screen(t, "permission"))
	r.RequireToken = true
	_, err := r.Respond(context.Background(), claudeSession(), Choice{Action: harness.ActionApprove})
	if !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v, want ErrStale for a tokenless answer", err)
	}
	if len(f.Keys) != 0 {
		t.Fatal("a tokenless answer still typed")
	}
}

func TestRespondWithoutAPaneRefuses(t *testing.T) {
	// Deliverable 4: no pane, no screen, no answer.
	r := &Responder{Peeker: &Peeker{Registry: registry(t)}}
	_, err := r.Respond(context.Background(), claudeSession(), Choice{Action: harness.ActionApprove})
	if !errors.Is(err, ErrNoScreen) {
		t.Fatalf("err = %v, want ErrNoScreen", err)
	}
}

func TestRespondWithAScreenButNoInputPathRefuses(t *testing.T) {
	r := &Responder{Peeker: peekerOn(t, screen(t, "permission"))}
	_, err := r.Respond(context.Background(), claudeSession(), Choice{Action: harness.ActionApprove})
	if !errors.Is(err, ErrNoPane) {
		t.Fatalf("err = %v, want ErrNoPane", err)
	}
}

func TestRespondTextAnswerIsPastedThenSubmitted(t *testing.T) {
	f, pf := fakePane()
	p := &Peeker{Registry: textAgentManifest(t), Screen: screenFunc(wordyPrompt())}
	r := &Responder{Peeker: p, Pane: pf}

	peek := mustPeek(t, p, wordySession())
	if _, ok := peek.Offer(harness.ActionText, 0); !ok {
		t.Fatalf("the test manifest's answers.text was not offered: %s", peek.Reason)
	}
	if _, err := r.Respond(context.Background(), wordySession(), Choice{Action: harness.ActionText, Text: "  use the staging bucket  ", Token: peek.Token}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if len(f.Pastes) != 1 || string(f.Pastes[0]) != "use the staging bucket" {
		t.Fatalf("Pastes = %q, want one trimmed paste", f.Pastes)
	}
	if got := keyNames(f); len(got) != 1 || got[0] != "enter" {
		t.Fatalf("keys = %v, want exactly one submit", got)
	}
}

func TestRespondRefusesTextThatCarriesControlCharacters(t *testing.T) {
	for _, bad := range []string{"line one\nline two", "esc\x1b[A", "bell\x07"} {
		f, pf := fakePane()
		p := &Peeker{Registry: textAgentManifest(t), Screen: screenFunc(wordyPrompt())}
		r := &Responder{Peeker: p, Pane: pf}
		_, err := r.Respond(context.Background(), wordySession(), Choice{Action: harness.ActionText, Text: bad})
		if !errors.Is(err, ErrUnsafeText) {
			t.Fatalf("text %q: err = %v, want ErrUnsafeText", bad, err)
		}
		if len(f.Pastes) != 0 || len(f.Keys) != 0 {
			t.Fatalf("text %q was partly typed: pastes %q keys %v", bad, f.Pastes, f.Keys)
		}
	}
}

func TestRespondRefusesEmptyText(t *testing.T) {
	p := &Peeker{Registry: textAgentManifest(t), Screen: screenFunc(wordyPrompt())}
	_, pf := fakePane()
	r := &Responder{Peeker: p, Pane: pf}
	if _, err := r.Respond(context.Background(), wordySession(), Choice{Action: harness.ActionText, Text: "   "}); !errors.Is(err, ErrEmpty) {
		t.Fatalf("err = %v, want ErrEmpty", err)
	}
}

func TestSubmitKeyComesFromTheManifest(t *testing.T) {
	reg := registry(t)
	if got := planFor(reg, "claude-code"); got.submit.Code != "enter" {
		t.Errorf("claude-code submit = %+v, want enter: its manifest says submit = cr", got.submit)
	}
	// An unknown harness falls back to a carriage return, which is what a TUI
	// in raw mode means by Enter.
	if got := planFor(reg, "nosuchagent"); got.submit.Code != "enter" {
		t.Errorf("unknown harness submit = %+v, want enter", got.submit)
	}
}

func TestKeyEventCoversHarnessKeyVocabulary(t *testing.T) {
	// Every key name harness.AnswerKeyBytes accepts must be deliverable, or an
	// offer could be shown and then refused at the moment of typing.
	for _, name := range []string{"enter", "esc", "escape", "tab", "space", "up", "down", "left", "right", "backspace", "y", "N", "7"} {
		if _, ok := harness.AnswerKeyBytes(name); !ok {
			t.Fatalf("harness does not know key %q; fix the test, not the code", name)
		}
		if _, ok := keyEvent(name); !ok {
			t.Errorf("keyEvent(%q) = not deliverable, but harness offers it", name)
		}
	}
	if _, ok := keyEvent("f13"); ok {
		t.Error("keyEvent accepted a name harness never produces")
	}
}
