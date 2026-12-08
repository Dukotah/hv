package respond

// Package notes for internal/hv/respond (peek / respond / queue). The
// project-wide plan is docs/ROADMAP.md; this file keeps only the decisions
// someone changing this package must not undo by accident.
//
//  1. Option parsing is hv's, because harness exposes no API that enumerates a
//     menu's numbered options. [ParseOptions] and matchOption are the only
//     prompt parsing here. If harness grows one, delete both and call it. A
//     menu laid out differently degrades to "no options", which refuses
//     rather than guesses.
//
//  2. A text answer to a prompt is single-line; a queued message is not.
//     safeText refuses control characters in a [Choice.Text], because a paste
//     into a program without DECSET 2004 submits on every newline. A queued
//     message goes through the same bracketed paste the gate test pins.
//
//  3. Rest is read off the screen. Hook state (internal/hv/hook) is ground
//     truth for "the turn ended"; Rest should prefer a hook-reported Stop and
//     keep the screen as the fallback (and for the draft check, which no hook
//     reports) — the same precedence fleet.Merge encodes.
//
//  4. No transport here. Everything is a plain value over a fleet.Session plus
//     a screen reader and an input path, so the daemon can expose these as
//     control verbs without this package knowing a socket exists.
//
//  5. Queue files are cache-dir state with an O_CREATE|O_EXCL lock and a
//     staleness break, so a hard-killed hv cannot wedge a queue. If two live
//     daemons ever share one cache dir deliberately, revisit [Queue.abandoned]:
//     it treats another pid's claim as abandonable.
//
//  6. AT-MOST-ONCE IS A CHOICE, AND IT LOSES MESSAGES. A claim is written
//     before the first byte and there is no retry after a crash, so a message
//     can be written off ([OutcomeAbandoned]) having possibly been delivered.
//     A retry could paste a stale instruction into a turn nobody wrote it for,
//     or answer an approval prompt with a stray submit. Do not add retries.
//
//  7. The manifest's [input] block is obeyed only as far as pane can: hv
//     refuses what it cannot honour ([ErrNeedsFocus], [ErrNoBracketedPaste])
//     rather than typing something the agent will not receive as one answer.
//     No backend implements [Focuser] yet, and image attachments are not
//     implemented.
//
//  8. A two-digit option is listed and refused: a TUI menu acts on the first
//     digit it receives, so typing 1 then 0 for option 10 selects option 1.
//
//  9. Writes have no deadline. A [Typist] write into a pane whose input drain
//     has stopped blocks [Deliverer.Deliver] and [Responder.Respond]. The fix
//     belongs in the daemon's pane wrapper, where the drain lives; abandoning
//     a half-written paste would make the outcome unknowable.
