package respond

import (
	"fmt"
	"strings"

	"github.com/Dukotah/hv/internal/hv/pane"
	"tuios.dev/harness"
)

// Focuser is the optional part of a [Typist] that can tell the program in the
// pane it has focus (a CSI I focus-in report).
//
// It is optional because pane.PaneBackend does not carry it: Phase 2b's
// interface has SendKey, SendMouse and Paste and no way to send a focus report,
// so a backend that can do it says so by implementing this. A harness whose
// manifest sets input.focus_before_submit (copilot, among the bundled ones)
// ignores a submit while it believes it is unfocused, so hv REFUSES to type
// into it through a Typist that cannot focus it, rather than pasting text that
// will never be submitted. See [ErrNeedsFocus].
type Focuser interface {
	SendFocus(focused bool) error
}

// PasteModer is the optional part of a [Typist] that can report whether the
// program in the pane has bracketed paste (DECSET 2004) switched on.
//
// It exists for THE PERMANENT GATE (docs/ROADMAP.md). x/vt sends a paste
// unbracketed when the program has not enabled the mode (vt.Emulator.Paste →
// pasteSequence), so a multi-line paste into such a pane arrives as a line and
// a carriage return, a line and a carriage return — a submit per line, which is
// exactly the zellij#3865 failure the gate exists to keep out of hv. A backend
// that can answer the question lets hv refuse instead; one that cannot is
// trusted, because refusing on an unknown would make the Fake-driven tests and
// every non-vt backend undeliverable.
//
// pane.VT satisfies this through its Modes method.
type PasteModer interface {
	Modes() pane.Modes
}

// typePlan is how one harness's prompt must be typed, read off its manifest's
// [input] block rather than assumed. Every field here is a manifest decision:
// which key submits, whether a paste may be bracketed, and whether the harness
// has to be told it has focus first.
type typePlan struct {
	harness   string
	submit    pane.KeyEvent
	bracketed bool
	focus     bool
}

// planFor reads a harness's [input] block. An unknown harness gets the defaults
// harness.Input documents for a TUI in raw mode: submit on a carriage return,
// bracketed paste allowed, no focus report.
func planFor(reg *harness.Registry, id string) typePlan {
	pl := typePlan{harness: id, submit: pane.KeyEvent{Code: "enter", Press: true}, bracketed: true}
	if reg == nil {
		return pl
	}
	m := reg.Lookup(id)
	if m == nil {
		return pl
	}
	in := m.Input
	if in.Submit == harness.SubmitLF {
		// Ctrl+J. Claude Code submits on a carriage return and inserts a
		// newline on Ctrl+J; another agent is the other way round, which is
		// why this is data.
		pl.submit = pane.KeyEvent{Text: "j", Mods: pane.ModCtrl, Press: true}
	}
	if in.BracketedPaste != nil {
		pl.bracketed = *in.BracketedPaste
	}
	pl.focus = in.FocusBeforeSubmit
	return pl
}

// check is the refusal, and it runs BEFORE anything is claimed or typed.
//
// Both branches are the same kind of mistake: typing text the agent will not
// receive as one answer. A harness that needs a focus report and a Typist that
// cannot send one would leave the text sitting unsubmitted in the input box,
// and — worse than losing it — the next delivery pass would see a draft in the
// box, decide the agent is not at rest, and wedge that session's queue for
// good. A multi-line paste that will not be bracketed is the gate's own bug.
func (pl typePlan) check(t Typist, text string) error {
	if pl.focus {
		if _, ok := t.(Focuser); !ok {
			return fmt.Errorf("%w: harness %s only takes a submit while it believes it has focus (manifest input.focus_before_submit), and this pane cannot send a focus report, so the text would sit unsubmitted in its input box", ErrNeedsFocus, pl.harness)
		}
	}
	if !multiLine(text) {
		return nil
	}
	if !pl.bracketed {
		return fmt.Errorf("%w: harness %s says its prompt must not be sent as a bracketed paste (manifest input.bracketed_paste = false), so each newline in a multi-line message would submit a line of it", ErrNoBracketedPaste, pl.harness)
	}
	if m, ok := t.(PasteModer); ok && !m.Modes().BracketedPaste {
		return fmt.Errorf("%w: the program in this pane has not switched bracketed paste on (DECSET 2004), so a multi-line paste would arrive as one submit per line — the zellij#3865 bug the ADR-001 gate exists to keep out", ErrNoBracketedPaste)
	}
	return nil
}

func multiLine(text string) bool { return strings.ContainsAny(text, "\n\r") }

// typeInto delivers words to an agent: a focus report when the manifest asks
// for one, the text as ONE paste, then the submit key as a separate press.
//
// Pasting rather than typing is the ADR-001 gate: a three-line answer must
// arrive as one three-line prompt, unsubmitted, which is exactly what Zellij's
// Windows port gets wrong (zellij#3865) and what x/vt was chosen for. The
// submit key is sent afterwards, once, so the agent receives one answer and not
// one per line.
//
// A manifest that forbids a bracketed paste gets the text typed character by
// character instead, which is still no second key encoder — each character is a
// pane.KeyEvent and the backend owns the bytes. check has already refused the
// multi-line case for such a harness.
func (pl typePlan) typeInto(t Typist, text string) error {
	if err := pl.check(t, text); err != nil {
		return err
	}
	if pl.focus {
		// check has already refused a Typist that is not a Focuser; the
		// checked assertion is here so a future caller that forgets check
		// gets a refusal rather than a panic on hv's write path.
		f, ok := t.(Focuser)
		if !ok {
			return fmt.Errorf("%w: harness %s", ErrNeedsFocus, pl.harness)
		}
		if err := f.SendFocus(true); err != nil {
			return fmt.Errorf("focus before submit: %w", err)
		}
	}
	if pl.bracketed {
		if err := t.Paste([]byte(text)); err != nil {
			return fmt.Errorf("paste answer: %w", err)
		}
	} else {
		for _, r := range text {
			if err := t.SendKey(runeKey(r)); err != nil {
				return fmt.Errorf("type answer: %w", err)
			}
		}
	}
	if err := t.SendKey(pl.submit); err != nil {
		return fmt.Errorf("submit answer: %w", err)
	}
	return nil
}

// runeKey is one character as a key event. Space and tab go by Code because
// they are keys with names in pane's table; everything else is literal text.
func runeKey(r rune) pane.KeyEvent {
	switch r {
	case ' ':
		return pane.KeyEvent{Code: "space", Press: true}
	case '\t':
		return pane.KeyEvent{Code: "tab", Press: true}
	}
	return pane.KeyEvent{Text: string(r), Press: true}
}
