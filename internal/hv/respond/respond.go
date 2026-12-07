package respond

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/pane"
	"tuios.dev/harness"
)

// Typist is the input path into one agent: the narrow part of
// pane.PaneBackend that this package needs. Any PaneBackend satisfies it,
// including pane.Fake, which is what every test here types into.
//
// It is deliberately keys-and-paste rather than bytes. Encoding a key for a PTY
// is the backend's job (pane.PaneBackend.SendKey, ADR-001 and Phase 2d), so
// this package never builds an escape sequence; it carries harness's key NAMES
// down to the backend and lets it encode. Paste is the backend's bracketed
// paste, which is the ADR-001 correctness gate: multi-line text must arrive as
// one multi-line prompt, unsubmitted.
type Typist interface {
	SendKey(pane.KeyEvent) error
	Paste(text []byte) error
}

var _ Typist = (*pane.Fake)(nil)

// PaneFunc returns the input path for a session, and false when hv owns no pane
// for it.
type PaneFunc func(sess fleet.Session) (Typist, bool)

// Choice is an answer a caller asks to send.
//
// Action is harness's vocabulary (harness.ActionApprove, ActionApproveAlways,
// ActionDeny, ActionChoose, ActionText). Option is the menu number for
// ActionChoose. Text is the words for ActionText.
//
// Token is the Token of the peek the human was shown. A caller that rendered a
// prompt to a human and is now sending what they picked MUST pass it: it is
// what makes "the screen moved under us" an ErrStale refusal instead of a
// keystroke into whatever is on the screen now.
type Choice struct {
	Action string `json:"action"`
	Option int    `json:"option,omitempty"`
	Text   string `json:"text,omitempty"`
	Token  string `json:"token,omitempty"`
}

// Result is what was sent.
type Result struct {
	// Peek is the FRESH reading the answer was validated against, not the one
	// the caller passed in. It is the record of what was on the screen at the
	// moment hv typed.
	Peek  Peek      `json:"peek"`
	Offer Offer     `json:"offer"`
	Text  string    `json:"text,omitempty"`
	At    time.Time `json:"at"`
}

// Responder sends an answer to a blocked agent.
//
// RequireToken refuses a Choice that carries no Token at all. A UI that showed
// a prompt to a human must set it; a one-shot CLI that peeks and answers in the
// same breath need not, because its peek IS the fresh peek.
type Responder struct {
	Peeker       *Peeker
	Pane         PaneFunc
	RequireToken bool
	Now          func() time.Time
}

func (r *Responder) now() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

var knownActions = map[string]bool{
	harness.ActionApprove:       true,
	harness.ActionApproveAlways: true,
	harness.ActionDeny:          true,
	harness.ActionChoose:        true,
	harness.ActionText:          true,
}

// Respond validates a choice against a fresh peek and, only if it survives
// every check, types it into the agent.
//
// The order of the checks is the safety boundary, and each one is a refusal
// rather than a fallback:
//
//  1. the action is one harness defines at all;
//  2. the session is blocked NOW, read from the live screen;
//  3. the reading came from a pane hv owns (no pane, no answer);
//  4. the matched rule offers answers at all;
//  5. the fresh peek's Token equals the one the human was shown;
//  6. the action (and, for choose, the option number) is one of the fresh
//     offers;
//  7. a text answer is plain text.
//
// Nothing is written to the agent before all seven pass.
func (r *Responder) Respond(ctx context.Context, sess fleet.Session, c Choice) (Result, error) {
	if r == nil || r.Peeker == nil {
		return Result{}, ErrNoRegistry
	}
	if !knownActions[c.Action] {
		return Result{}, fmt.Errorf("%w: %q is not an answer harness defines (approve, approve_always, deny, choose, text)", ErrNotOffered, c.Action)
	}

	fresh, err := r.Peeker.Peek(ctx, sess)
	if err != nil {
		return Result{}, err
	}
	if !fresh.Blocked {
		return Result{}, fmt.Errorf("respond %q: %w: %s", sess.ID, ErrNotBlocked, fresh.Reason)
	}
	if fresh.Source != SourceScreen {
		return Result{}, fmt.Errorf("respond %q: %w: %s", sess.ID, ErrNoScreen, fresh.Reason)
	}
	if len(fresh.Answers) == 0 {
		return Result{}, fmt.Errorf("respond %q: %w: %s", sess.ID, ErrNoAnswers, fresh.Reason)
	}
	switch {
	case c.Token == "" && r.RequireToken:
		return Result{}, fmt.Errorf("respond %q: %w: the answer carries no peek token, so hv cannot tell whether the prompt is still the one you read", sess.ID, ErrStale)
	case c.Token != "" && c.Token != fresh.Token:
		return Result{}, fmt.Errorf("respond %q: %w: peeked %s, now %s (%s)", sess.ID, ErrStale, c.Token, fresh.Token, fresh.Reason)
	}

	offer, ok := fresh.Offer(c.Action, c.Option)
	if !ok {
		return Result{}, fmt.Errorf("respond %q: %w: %s offers %s", sess.ID, ErrNotOffered, describeAction(c), offered(fresh))
	}

	text := ""
	if c.Action == harness.ActionText {
		if text, err = safeText(c.Text); err != nil {
			return Result{}, fmt.Errorf("respond %q: %w", sess.ID, err)
		}
	}

	typist, ok := r.pane(sess)
	if !ok {
		return Result{}, fmt.Errorf("respond %q: %w", sess.ID, ErrNoPane)
	}

	if c.Action == harness.ActionText {
		if err := planFor(r.Peeker.Registry, sess.Harness).typeInto(typist, text); err != nil {
			return Result{}, fmt.Errorf("respond %q: %w", sess.ID, err)
		}
	} else if err := sendKeys(typist, offer.Keys); err != nil {
		return Result{}, fmt.Errorf("respond %q: %w", sess.ID, err)
	}

	return Result{Peek: fresh, Offer: offer, Text: text, At: r.now()}, nil
}

func (r *Responder) pane(sess fleet.Session) (Typist, bool) {
	if r.Pane == nil {
		return nil, false
	}
	t, ok := r.Pane(sess)
	if !ok || t == nil {
		return nil, false
	}
	return t, true
}

func describeAction(c Choice) string {
	if c.Action == harness.ActionChoose {
		return fmt.Sprintf("choose %d", c.Option)
	}
	return c.Action
}

func offered(p Peek) string {
	if len(p.Answers) == 0 {
		return "nothing"
	}
	parts := make([]string, 0, len(p.Answers))
	for _, o := range p.Answers {
		if o.Action == harness.ActionChoose {
			parts = append(parts, fmt.Sprintf("choose %d (%s)", o.Option, o.Label))
			continue
		}
		parts = append(parts, o.Action)
	}
	return strings.Join(parts, ", ")
}

// safeText checks a free-text answer. Control characters are refused rather
// than stripped: a newline mid-answer would submit half of it, an escape could
// dismiss the prompt or start a sequence the TUI reads as a key, and silently
// editing what a human asked to send is its own kind of wrong.
func safeText(s string) (string, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return "", ErrEmpty
	}
	if !utf8.ValidString(t) {
		return "", fmt.Errorf("%w: the text is not valid UTF-8", ErrUnsafeText)
	}
	for _, r := range t {
		if r == '\t' {
			continue
		}
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: it holds %q", ErrUnsafeText, r)
		}
	}
	return t, nil
}

// keyEvent turns one harness key name into a pane key event. harness's names
// (enter, esc, tab, space, the arrows, backspace, or one printable character)
// are a subset of the names pane.KeyEvent.Code takes, so this is a rename, not
// an encoding: the backend owns the bytes.
func keyEvent(name string) (pane.KeyEvent, bool) {
	if utf8.RuneCountInString(name) == 1 {
		r, _ := utf8.DecodeRuneInString(name)
		if r != utf8.RuneError && unicode.IsPrint(r) && r != ' ' {
			return pane.KeyEvent{Text: name, Press: true}, true
		}
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "enter":
		return pane.KeyEvent{Code: "enter", Press: true}, true
	case "esc", "escape":
		return pane.KeyEvent{Code: "esc", Press: true}, true
	case "tab":
		return pane.KeyEvent{Code: "tab", Press: true}, true
	case "space":
		return pane.KeyEvent{Code: "space", Press: true}, true
	case "backspace":
		return pane.KeyEvent{Code: "backspace", Press: true}, true
	case "up":
		return pane.KeyEvent{Code: "up", Press: true}, true
	case "down":
		return pane.KeyEvent{Code: "down", Press: true}, true
	case "left":
		return pane.KeyEvent{Code: "left", Press: true}, true
	case "right":
		return pane.KeyEvent{Code: "right", Press: true}, true
	}
	return pane.KeyEvent{}, false
}

func sendKeys(t Typist, names []string) error {
	if len(names) == 0 {
		return fmt.Errorf("%w: the offer names no keys", ErrNotOffered)
	}
	for _, n := range names {
		k, ok := keyEvent(n)
		if !ok {
			return fmt.Errorf("%w: harness key %q is not a key hv can deliver", ErrNotOffered, n)
		}
		if err := t.SendKey(k); err != nil {
			return fmt.Errorf("send key %q: %w", n, err)
		}
	}
	return nil
}
