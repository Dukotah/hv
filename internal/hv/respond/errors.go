package respond

import "errors"

// The refusals. Every one of these is a REFUSAL to type into an agent, and
// callers are expected to show them verbatim: the same discipline as actions'
// sentinel errors (ErrNotAttachable and friends), for the same reason — a
// mystery is worse than a rejection.
var (
	// ErrNotBlocked means the session is not waiting on the human, so there is
	// no prompt to answer. Typing into a working agent is an interruption; use
	// the Queue instead.
	ErrNotBlocked = errors.New("respond: session is not blocked on a prompt")

	// ErrNoScreen means hv owns no pane for this session, so there is no screen
	// to read a prompt or its options out of. Phase 1 sessions are observable
	// only; see the package comment.
	ErrNoScreen = errors.New("respond: hv owns no pane for this session, so there is no screen to read")

	// ErrNoAnswers means the prompt was read but its rule offers no answer at
	// all (harness.Answers.Any is false). Guessing a keystroke here is exactly
	// what this package exists not to do.
	ErrNoAnswers = errors.New("respond: the matched rule offers no answer for this prompt")

	// ErrNotOffered means the requested action was not one of the answers the
	// peek offered. This is the safety boundary: an action that was not shown
	// to the human is never sent.
	ErrNotOffered = errors.New("respond: that answer was not offered for this prompt")

	// ErrStale means the screen changed between the peek the caller was shown
	// and the answer it asked to send, so the answer may no longer mean what
	// the human read. Peek again.
	ErrStale = errors.New("respond: the prompt changed since it was peeked")

	// ErrUnsafeText means a free-text answer carried control characters. A
	// newline would submit a half-typed answer and an escape could dismiss the
	// prompt or be read as a key sequence, so text answers are plain text only.
	ErrUnsafeText = errors.New("respond: a text answer may not carry control characters")

	// ErrNoPane means no input path was supplied for the session, even though
	// the peek could read its screen. A caller that can read a pane but not
	// write it is misconfigured.
	ErrNoPane = errors.New("respond: no input path for this session")

	// ErrNoRegistry means no harness registry was loaded, so no manifest can
	// say what the screen means.
	ErrNoRegistry = errors.New("respond: no harness registry loaded")

	// ErrNeedsFocus means the harness only accepts a submit while it believes
	// it has focus (its manifest's input.focus_before_submit) and the pane
	// cannot send a focus report. Typing anyway would leave the text
	// unsubmitted in the agent's input box, and the next delivery pass would
	// read that draft as "not at rest" and wedge the session's queue, so this
	// is a refusal. See [Focuser].
	ErrNeedsFocus = errors.New("respond: this harness needs a focus report before a submit and this pane cannot send one")

	// ErrNoBracketedPaste means a multi-line message cannot be delivered,
	// because either the manifest forbids a bracketed paste or the program in
	// the pane has not switched DECSET 2004 on. An unbracketed multi-line
	// paste is a submit per line: THE PERMANENT GATE (docs/ROADMAP.md,
	// zellij#3865). See [PasteModer].
	ErrNoBracketedPaste = errors.New("respond: a multi-line message would not be sent as a bracketed paste, so each line would submit separately")

	// ErrEmpty means a queued message or text answer was empty after trimming.
	ErrEmpty = errors.New("respond: nothing to send")
)
