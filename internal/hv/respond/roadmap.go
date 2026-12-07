package respond

// Package-local debt notes for Phase 3b (peek / respond / queue), kept in code
// next to the thing they describe, as internal/hv/{fleet,pane,ui} do.
//
//  1. OPTION PARSING IS THE ONE THING harness DOES NOT OWN. harness decides
//     which rule matched, what kind of prompt it is, which actions answer it
//     and what bytes each action sends, but it exposes no API that enumerates
//     a menu's numbered options, and harness.ChooseDigit is meaningless
//     without them — nor does it expose a "does this option label match this
//     answer's option prefix" helper, which the approve/approve_always guards
//     need. [ParseOptions] and matchOption are hv's, and they are the only
//     prompt parsing in this package. If harness grows an Options(id, rule,
//     tail) API, delete both and call it: the manifests already carry the
//     knowledge, and a second parser is a second thing to rot. The regex is
//     written against the layouts quoted in claude-code.toml's own comments,
//     so a TUI that renumbers its menu differently degrades to "no options",
//     which refuses rather than guesses.
//
//  2. A TEXT ANSWER TO A PROMPT IS SINGLE-LINE, A QUEUED MESSAGE IS NOT. See
//     safeText: control characters (newlines included) are refused in a
//     [Choice.Text], because an approval prompt's text field is one line and a
//     paste into a pane whose program has not enabled DECSET 2004 submits on
//     every newline. A queued message has no such limit — it is delivered to
//     an input box at rest, through the same bracketed paste the gate test
//     pins. If a real agent turns up whose prompt takes a multi-line answer,
//     the fix is to read harness.Input.BracketedPaste for the harness and
//     allow newlines only when the manifest says the paste will be bracketed;
//     the gate test already covers the bytes.
//
//  3. REST IS READ OFF THE SCREEN, WHICH IS THE WEAKER SOURCE. [Peeker.Rest]
//     uses harness's screen rules plus the manifest's [prompt_box] block. Hook
//     state (internal/hv/hook) is ground truth for "the turn ended" and
//     arrives on the transition rather than on a poll, so once Phase 3a's
//     Source is wired into the daemon, Rest should prefer a hook-reported Stop
//     over a screen rule and keep the screen as the fallback — exactly the
//     precedence fleet.Merge already encodes. It still needs the screen for
//     the draft check, because no hook reports what is typed in the box.
//
//  4. NO TRANSPORT HERE. Everything in this package is a plain value over a
//     fleet.Session plus two function fields (a screen reader and an input
//     path), so the daemon can expose peek/respond/queue as control verbs
//     without this package knowing a socket exists. Deliberate: the daemon
//     lane owns the proto, and a verb set defined here would be defined twice.
//
//  5. QUEUE FILES ARE CACHE-DIR STATE WITH A LOCK FILE, which is a stronger
//     discipline than internal/hv/hook's last-writer-wins statefile and a
//     weaker one than a database. The lock is O_CREATE|O_EXCL with a staleness
//     break, so a hard-killed hv cannot wedge a session's queue; the in-process
//     mutex above it is what makes the normal case free of filesystem races.
//     If hv ever runs two daemons against one cache dir deliberately, revisit
//     [Queue.abandoned]: it treats a claim from another pid as abandonable,
//     which is right for a crashed predecessor and wrong for a live peer.
//
//  6. AT-MOST-ONCE IS A CHOICE, AND IT LOSES MESSAGES. A claim written before
//     the first byte, and no retry after a crash, means a message can be
//     written off ([OutcomeAbandoned]) having possibly been delivered. The
//     alternative — retry — can paste a stale instruction into a turn nobody
//     wrote it for, and if the agent has since reached an approval prompt the
//     stray submit answers it. The abandoned record is deliberately visible so
//     a human can requeue deliberately; a UI should show it.
//
//  7. THE MANIFEST'S [input] BLOCK IS OBEYED ONLY AS FAR AS pane CAN. typing.go
//     reads submit, bracketed_paste and focus_before_submit, and refuses what
//     it cannot honour ([ErrNeedsFocus], [ErrNoBracketedPaste]) rather than
//     typing something the agent will not receive as one answer. Two pieces are
//     still missing and both belong to Phase 2b, not here:
//     pane.PaneBackend has no way to send a focus-in report, so hv refuses to
//     deliver to copilot (the one bundled manifest with
//     focus_before_submit = true) until a backend implements [Focuser]; and
//     harness.Input.Images (path_paste / path_text / none) is unimplemented, so
//     a queued message carries no attachment.
//
//  8. A TWO-DIGIT OPTION IS LISTED AND REFUSED. harness.ChooseDigit says "the
//     option's number, typed as digits", but a TUI menu acts on the first digit
//     it receives, so typing 1 then 0 for option 10 selects option 1 — and on a
//     permission prompt option 1 is routinely "Yes". hv therefore offers no
//     choose answer above maxDigitOption, says so in [Peek.Reason], and leaves
//     such an option to be picked in the pane. If harness grows a way to say
//     that a given TUI buffers digits before acting, this cap should read it.
//
//  9. WRITES HAVE NO DEADLINE. A [Typist] write goes into x/vt's unbuffered
//     input pipe (pane.PaneBackend.Input: "the caller MUST drain it for the
//     pane's whole life"), so a pane whose drain has stopped blocks
//     [Deliverer.Deliver] and [Responder.Respond] indefinitely, and neither
//     consults its context once it starts typing. A deadline cannot simply be
//     bolted on: abandoning a half-written paste makes the outcome unknowable,
//     which is worse than blocking under the at-most-once rule. The real fix is
//     a write deadline in the daemon's pane wrapper, where the drain lives.
