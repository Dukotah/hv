package agentapi

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"tuios.dev/harness"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/respond"
)

// SendOptions shapes [API.Send].
type SendOptions struct {
	// NoSubmit pastes the text and leaves it in the agent's input box.
	NoSubmit bool
	// Force types even when the agent is not at rest (working, on a prompt,
	// unidentified, or holding a draft). It never bypasses the paste gate.
	Force bool
	// Confirm, when > 0 and the text was submitted to an agent that was at
	// rest, waits up to this long for the agent to LEAVE that state, and
	// reports what it saw in [SendResult].StateAfter. It is what makes a
	// following `hv wait -for idle` safe: once the agent has been seen
	// working, an idle reading can only be the end of the new turn.
	Confirm time.Duration
	// Poll is the confirm poll interval; 0 means 200ms.
	Poll time.Duration
	// Queue holds the text when the agent is not at rest, for the daemon to
	// deliver once when it is (issue #53). An agent already at rest with
	// nothing held gets it now. It cannot be combined with Force or NoSubmit.
	Queue bool
}

// SendResult is what [API.Send] did.
type SendResult struct {
	Schema int `json:"schema"`
	// Agent is the agent as it was read just BEFORE the text was typed.
	Agent     Agent  `json:"agent"`
	Sent      bool   `json:"sent"`
	Submitted bool   `json:"submitted"`
	Bytes     int    `json:"bytes"`
	Forced    bool   `json:"forced"`
	Rest      string `json:"rest"`
	// StateAfter is the state observed after a confirmed submit, "" when no
	// confirmation was attempted. Confirmed is true when the agent was seen
	// to leave its resting state within SendOptions.Confirm.
	StateAfter string `json:"stateAfter,omitempty"`
	Confirmed  bool   `json:"confirmed"`
	// Answered is true when a forced option number was sent as the answer to
	// the numbered menu on the screen: Keys are the keys pressed (the
	// manifest's own), and nothing was pasted or submitted.
	Answered bool     `json:"answered,omitempty"`
	Keys     []string `json:"keys,omitempty"`
	// Queued is true when the text was held rather than typed (SendOptions
	// .Queue): QueueID names it for `hv queue cancel`, and Pending is how many
	// messages are now held for the agent, this one included.
	Queued  bool   `json:"queued,omitempty"`
	QueueID string `json:"queueId,omitempty"`
	Pending int    `json:"pending,omitempty"`
}

// Send types text into an agent as ONE paste and submits it with the harness's
// submit key.
//
// It refuses, writing nothing, with an error wrapping [ErrRefused] unless the
// agent is at rest — idle at an empty prompt, by its harness manifest's own
// reading (respond.Peeker.Rest) — or Force is set. Typing into a working agent
// interrupts it, and typing into an approval prompt answers a question nobody
// read. The paste gate ([respond.ErrNoBracketedPaste], [respond.ErrNeedsFocus])
// is enforced even with Force.
//
// It types at most once. An error wrapping [ErrDelivery] means the write
// failed part-way and the text MAY have arrived; it is not retried.
func (a *API) Send(ctx context.Context, ref, text string, o SendOptions) (SendResult, error) {
	out := SendResult{Schema: Schema}
	msg, err := respond.CheckText(text)
	if err != nil {
		return out, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	if o.Queue && (o.Force || o.NoSubmit) {
		return out, fmt.Errorf("%w: a queued message is always submitted, and only to an agent at rest: drop force and no-submit", ErrBadInput)
	}
	if o.Queue && a.Queue == nil {
		return out, ErrNoQueue
	}
	r, err := a.readRef(ctx, ref, 0)
	if err != nil {
		return out, err
	}
	out.Agent = r.agent
	if r.agent.Exited {
		return out, fmt.Errorf("%w: %s has exited; there is nothing to type into", ErrRefused, r.agent.Name)
	}
	if r.snap == nil {
		return out, fmt.Errorf("%w: %s", ErrRefused, r.agent.Why)
	}

	lines, shown := r.lines, r.shown
	pk := &respond.Peeker{
		Registry: a.registry(),
		Screen:   func(context.Context, fleet.Session) ([]string, bool) { return lines, len(lines) > 0 },
		// The faint-blanked view, so Claude Code's suggested next prompt is
		// not refused as somebody's draft.
		Shown: func(context.Context, fleet.Session) ([]string, bool) { return shown, len(shown) > 0 },
		Turn:  hookTurn(r.agent),
	}
	rest, err := pk.Rest(ctx, fleet.Session{ID: r.agent.ID, Harness: r.agent.Harness})
	if err != nil {
		return out, err
	}
	out.Rest = rest.Reason

	t := &paneTypist{
		c: a.Conn, ctx: ctx, sid: r.agent.ID, pid: r.agent.PaneID,
		modes: r.snap.Modes,
	}

	// Queued: held unless the agent is at rest now with nothing held before
	// it, so a message never overtakes an older one.
	if o.Queue {
		held := 0
		if key, ok := QueueKey(r.agent); ok {
			p, err := a.Queue.Pending(key)
			if err != nil {
				return out, err
			}
			held = len(p)
		}
		if held > 0 || !rest.AtRest {
			return out, a.hold(r, t, msg, rest, &out)
		}
	}

	if !rest.AtRest {
		if !o.Force {
			return out, fmt.Errorf("%w: %s is not at rest (state %s): %s — wait for it, or pass -force (force: true over MCP) to type anyway", ErrRefused, r.agent.Name, r.agent.State, rest.Reason)
		}
		out.Forced = true
	}

	// A bare option number forced into an agent sitting on a numbered menu is
	// an answer, not a message. Typed as a paste plus Enter it is neither: a
	// menu does not read a paste as a key press, so Claude Code kept the
	// question open and queued "1" as the person's NEXT prompt. The answer
	// goes through respond.Responder instead, which presses the key the
	// manifest's [answers] block names for that option, and nothing else.
	if out.Forced && fleet.State(r.agent.State) == fleet.StateNeedsInput {
		if n, ok := optionNumber(msg); ok {
			answered, err := a.answerOption(ctx, r, pk, t, n, &out, o)
			if answered || err != nil {
				return out, err
			}
		}
	}

	if err := respond.TypeText(a.registry(), r.agent.Harness, t, msg, !o.NoSubmit); err != nil {
		if t.wrote {
			return out, fmt.Errorf("%w: %w (the text may have reached the agent; not retried)", ErrDelivery, err)
		}
		if errors.Is(err, respond.ErrNoBracketedPaste) || errors.Is(err, respond.ErrNeedsFocus) {
			return out, fmt.Errorf("%w: %w", ErrRefused, err)
		}
		return out, err
	}
	out.Sent, out.Submitted, out.Bytes = true, !o.NoSubmit, len(msg)

	if out.Submitted && o.Confirm > 0 && rest.AtRest {
		out.StateAfter, out.Confirmed = a.confirmLeft(ctx, r.info.ID, rest.State, o)
	}
	return out, nil
}

// hookTurn hands an agent's hook-decided state to respond.Peeker.Rest, which
// prefers it to the screen for whether the turn has ended (issue #47). read
// has already applied the hook exactly as `hv status` does — including
// fleet.Released, which un-believes an answered permission prompt — so a
// reading whose source is the hook is the hook's word, and any other is not.
func hookTurn(ag Agent) respond.TurnFunc {
	if ag.Source != SourceHook {
		return nil
	}
	st, why := fleet.State(ag.State), ag.Why
	return func(context.Context, fleet.Session) (fleet.State, string, bool) { return st, why, true }
}

// optionNumber reads text as a menu option number: digits only, 1 or more.
func optionNumber(text string) (int, bool) {
	s := strings.TrimSpace(text)
	if s == "" || len(s) > 2 {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// answerOption answers the numbered menu on r's screen with option n. It
// returns answered=false, and no error, when the screen holds no menu hv knows
// how to answer, so the caller types the text as before. An option the menu
// does not offer is refused, with nothing typed: pressing a digit the menu
// does not list, or pasting it, does something nobody asked for.
func (a *API) answerOption(ctx context.Context, r reading, pk *respond.Peeker, t *paneTypist, n int, out *SendResult, o SendOptions) (bool, error) {
	sess := fleet.Session{ID: r.agent.ID, Harness: r.agent.Harness, State: fleet.StateNeedsInput}
	rs := &respond.Responder{Peeker: pk, Pane: func(fleet.Session) (respond.Typist, bool) { return t, true }}
	res, err := rs.Respond(ctx, sess, respond.Choice{Action: harness.ActionChoose, Option: n})
	switch {
	case err == nil:
	case errors.Is(err, respond.ErrNotOffered):
		return false, fmt.Errorf("%w: %s is on a menu that does not offer option %d: %w — nothing was typed", ErrRefused, r.agent.Name, n, err)
	case t.wrote:
		return true, fmt.Errorf("%w: %w (the answer may have reached the agent; not retried)", ErrDelivery, err)
	default:
		// No menu hv can answer (no [answers] block, or no prompt read):
		// type the text as before.
		return false, nil
	}
	out.Sent, out.Bytes = true, len(res.Offer.Bytes)
	out.Answered, out.Keys = true, res.Offer.Keys
	if o.Confirm > 0 {
		out.StateAfter, out.Confirmed = a.confirmLeft(ctx, r.info.ID, fleet.StateNeedsInput, o)
	}
	return true, nil
}

// confirmLeft polls until the agent's state differs from before, or the
// confirm window closes, and returns the last state seen.
func (a *API) confirmLeft(ctx context.Context, id string, before fleet.State, o SendOptions) (string, bool) {
	poll := o.Poll
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	end := a.now().Add(o.Confirm)
	last := string(before)
	for {
		select {
		case <-ctx.Done():
			return last, false
		case <-time.After(poll):
		}
		ag, err := a.Status(ctx, id)
		if err == nil {
			last = ag.State
			if ag.State != string(before) && ag.State != StateUnknown {
				return last, true
			}
		}
		if !a.now().Before(end) {
			return last, false
		}
	}
}

// pasteSettle is the gap left between a paste and the submit key. A TUI reads
// its input in chunks, and an Enter that arrives in the same read as the end
// of a paste can be taken as part of it; a short pause makes the submit a
// separate key press, as it is when a human types it.
const pasteSettle = 150 * time.Millisecond

// paneTypist is a respond.Typist over the daemon protocol: SendKey is
// pane.input, Paste is pane.write with Bracketed set, so the daemon's backend
// encodes keys and owns the paste sanitiser. Every call is synchronous, so an
// error is the caller's error rather than a log line. Modes come from the
// snapshot the decision was made on, which is what lets the paste gate refuse
// a multi-line paste into a program that has not switched bracketed paste on.
type paneTypist struct {
	c         Conn
	ctx       context.Context
	sid, pid  string
	modes     pane.Modes
	wrote     bool
	lastPaste time.Time
}

var (
	_ respond.Typist     = (*paneTypist)(nil)
	_ respond.PasteModer = (*paneTypist)(nil)
)

func (t *paneTypist) Modes() pane.Modes { return t.modes }

func (t *paneTypist) SendKey(k pane.KeyEvent) error {
	if !t.lastPaste.IsZero() {
		if d := pasteSettle - time.Since(t.lastPaste); d > 0 {
			time.Sleep(d)
		}
	}
	t.wrote = true
	return t.c.SendPaneKey(t.ctx, t.sid, t.pid, k)
}

func (t *paneTypist) Paste(text []byte) error {
	t.wrote = true
	n, err := t.c.WritePane(t.ctx, t.sid, t.pid, text, true)
	t.lastPaste = time.Now()
	if err == nil && n != len(text) {
		err = fmt.Errorf("short write: %d of %d bytes", n, len(text))
	}
	return err
}
