// Package respond is the other half of the Inbox: seeing what an agent is
// blocked on, answering it, and holding an answer for an agent that is busy.
//
// Phase 1 made hv able to say "this agent is waiting on you". Saying so is only
// half the product — the cost of running eight agents is the context switch of
// attaching to one, finding your place in its screen, and reading the prompt
// before you can type a single character. This package removes that:
//
//   - [Peeker.Peek] reports what an agent is blocked on and which answers are
//     available, with the manifest rule that produced the reading named in the
//     result, so a wrong answer is traceable to one rule (fleet's StateReason
//     contract).
//   - [Responder.Respond] sends one of those answers, and REFUSES anything
//     Peek did not offer. See the safety boundary below.
//   - [Queue] holds text for an agent and [Deliverer.Deliver] types it in when
//     the agent next comes to rest, so a busy agent can be answered without
//     interrupting its turn.
//
// # Nothing here classifies a prompt
//
// The vocabulary is tuios.dev/harness's, not hv's. The prompt kinds are
// harness.PromptKind*, the actions are harness.Action* ("approve",
// "approve_always", "deny", "choose", "text"), the keys each action sends come
// from harness.Answer.KeyBytes / harness.AnswerKeyBytes, and whether a rule can
// be answered at all is harness.Answers.Any. A rule that offers nothing is
// refused, never guessed at. The one thing this package parses itself is the
// numbered option list on the screen, because harness has no API that
// enumerates options (see options.go).
//
// # The safety boundary
//
// Writing an unvalidated keystroke into an agent's approval prompt can approve
// an action the human never saw: "2" is "Yes, and don't ask again" on one menu
// and "No" on another. So Respond does not take bytes, and does not take an
// action on trust. Every Peek carries a [Peek.Token] — a digest of the harness,
// the rule, the prompt line and every offer. Respond re-peeks the live screen,
// requires the fresh token to equal the one the caller was shown, requires the
// chosen action to be one of the fresh offers, and only then types. A screen
// that changed between the peek and the answer is [ErrStale], not a best guess.
//
// # The manifest decides how hv types
//
// How a prompt is submitted, whether it may be sent as a bracketed paste, and
// whether the harness has to be told it has focus first are all the manifest's
// [input] block, not hv's assumptions (typing.go). Where hv cannot honour what
// the block says, it refuses: a harness that needs a focus report through a
// pane that cannot send one is [ErrNeedsFocus], and a multi-line message that
// would not be bracketed — because the manifest forbids it, or because the
// program in the pane has not switched DECSET 2004 on — is
// [ErrNoBracketedPaste], which is THE PERMANENT GATE (zellij#3865) enforced
// from hv's own side.
//
// # Sessions hv does not own
//
// A Phase 1 session has no pane, so there is no screen text, so there is
// nothing to read a prompt or an option list out of. Peek says exactly that:
// Source is [SourceNone], Blocked may still be true (the fleet listing or a
// hook said needs_input), Answers is empty, and Reason states that the reading
// is impossible rather than guessed. Respond on such a session is
// [ErrNoScreen]. That is an honest documented state, and it is the reason
// Phase 3b is gated on Phase 2's panes rather than shipping with Phase 1.
package respond
