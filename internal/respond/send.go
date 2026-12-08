package respond

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"tuios.dev/harness"
)

// This file is the exported face of the typing path for a caller that sends
// words to an agent NOW, rather than through the [Queue]: `hv send` and the
// MCP server's send_to_agent. It adds no second way to type. Everything goes
// through the same typePlan — the manifest's [input] block, the focus refusal
// and THE PERMANENT GATE on multi-line pastes — that [Deliverer] and
// [Responder] use, so a message typed by a script cannot reach an agent by a
// path the Console's own delivery would have refused.
//
// At-most-once is the caller's half of the contract and is simple for a
// synchronous sender: it types once and never retries. An error out of
// [TypeText] after the paste began does not prove the agent received nothing,
// so a caller must report it as "may have been delivered", never resend.

// CheckText validates a message for [TypeText] and returns it normalised:
// CRLF and lone CR become LF, and trailing whitespace is trimmed (a trailing
// newline would be a second submit). Unlike a text ANSWER to a prompt (see
// safeText), a message may span several lines — it goes as one bracketed
// paste — but no other control character is allowed: an escape could be read
// by the agent's TUI as a key, and silently stripping one edits what the
// caller asked to send.
func CheckText(s string) (string, error) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimRight(s, " \t\n")
	if strings.TrimSpace(s) == "" {
		return "", ErrEmpty
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("%w: the text is not valid UTF-8", ErrUnsafeText)
	}
	for _, r := range s {
		if r == '\n' || r == '\t' {
			continue
		}
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: it holds %q", ErrUnsafeText, r)
		}
	}
	return s, nil
}

// CheckTyping reports whether text can be typed into the agent behind t at
// all, by the rules of harnessID's manifest. It writes nothing. A non-nil
// error is one of the refusals ([ErrNeedsFocus], [ErrNoBracketedPaste]).
func CheckTyping(reg *harness.Registry, harnessID string, t Typist, text string) error {
	return planFor(reg, harnessID).check(t, text)
}

// TypeText types text into the agent behind t as ONE paste and, when submit is
// true, then presses the harness's submit key once. It runs [CheckTyping]
// first and writes nothing if that refuses. The text should already have been
// through [CheckText].
func TypeText(reg *harness.Registry, harnessID string, t Typist, text string, submit bool) error {
	pl := planFor(reg, harnessID)
	if submit {
		return pl.typeInto(t, text)
	}
	if err := pl.check(t, text); err != nil {
		return err
	}
	// Without a submit the focus report is pointless (it exists only so the
	// submit is honoured) and is skipped; the paste itself is the same one
	// typeInto makes.
	if pl.bracketed {
		if err := t.Paste([]byte(text)); err != nil {
			return fmt.Errorf("paste: %w", err)
		}
		return nil
	}
	for _, r := range text {
		if err := t.SendKey(runeKey(r)); err != nil {
			return fmt.Errorf("type: %w", err)
		}
	}
	return nil
}
