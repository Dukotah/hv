package respond

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// Rest is whether an agent is ready to be handed a queued message, and why.
//
// "At rest" is stricter than "not working". An agent sitting on an approval
// prompt is not at rest: text typed there would be read as the answer to a
// question the person never saw. An agent whose input box already holds a draft
// is not at rest either, because a paste would land in the middle of what
// somebody was typing. And an agent hv cannot see is never at rest — a queued
// message is never delivered blind.
type Rest struct {
	AtRest bool        `json:"at_rest"`
	State  fleet.State `json:"state"`
	Draft  bool        `json:"draft,omitempty"`
	Reason string      `json:"reason"`
}

// TurnFunc reports what an agent's own hook last said about its turn: the
// state it recorded and the hook's reason. ok is false when no hook spoke for
// this session, or when what it said is no longer believed (fleet.Released).
type TurnFunc func(ctx context.Context, sess fleet.Session) (state fleet.State, reason string, ok bool)

// Rest reads whether an agent is at rest, from the same screen and the same
// manifests Peek uses: harness's own classification for the state, and the
// manifest's [prompt_box] block (harness.Registry.BoxDraft) for whether a
// human has unsent text in the input box. The box is read from p.Shown when
// it is set, so a faint suggestion is not mistaken for a draft.
//
// When p.Turn reports a hook state of working, idle or done, that decides
// whether the turn has ended,
// as it does in fleet.Merge: the hook is the agent saying so, the screen is hv
// reading it. The screen is still read for two things no hook reports: an
// unsent draft in the input box, and a menu or form on the screen (a screen
// rule reporting needs_input or limit_reached), which keeps the agent from
// being at rest whatever the hook last said, because text typed there would
// answer a question nobody read.
func (p *Peeker) Rest(ctx context.Context, sess fleet.Session) (Rest, error) {
	if p == nil || p.Registry == nil {
		return Rest{}, ErrNoRegistry
	}
	tail, ok := p.screen(ctx, sess)
	if !ok {
		return Rest{Reason: noScreenReason + " — a queued message is never delivered to a session hv cannot see"}, nil
	}
	if sess.Harness == "" {
		return Rest{Reason: "no harness manifest identified the agent in this pane, so hv cannot tell whether it is at rest"}, nil
	}
	// The state is read with Claude Code's @-mention menu blanked, as the fleet
	// reads it (fleet.MaskMentionMenu); the box below is read from the screen
	// as it is, row for row with Shown.
	state, rule, matched := p.Registry.Classify(sess.Harness, fleet.MaskMentionMenu(sess.Harness, tail))
	if hs, why, ok := p.turn(ctx, sess); ok {
		return p.restFromHook(ctx, sess, tail, hs, why, state, rule, matched), nil
	}
	if !matched {
		return Rest{Reason: fmt.Sprintf("harness %s read the screen and no rule matched, so hv cannot tell whether the agent is at rest", sess.Harness)}, nil
	}
	out := Rest{State: mapState(state)}
	if out.State != fleet.StateIdle && out.State != fleet.StateDone {
		out.Reason = fmt.Sprintf("harness %s screen rule %d reports %s, not rest", sess.Harness, rule, state)
		return out, nil
	}
	if p.draft(ctx, sess, tail) {
		out.Draft = true
		out.Reason = fmt.Sprintf("harness %s reports the agent at rest, but its input box holds unsent text: hv will not paste into somebody's draft", sess.Harness)
		return out, nil
	}
	out.AtRest = true
	out.Reason = fmt.Sprintf("harness %s screen rule %d reports %s with an empty input box", sess.Harness, rule, state)
	return out, nil
}

func (p *Peeker) turn(ctx context.Context, sess fleet.Session) (fleet.State, string, bool) {
	if p.Turn == nil {
		return "", "", false
	}
	st, why, ok := p.Turn(ctx, sess)
	if !ok {
		return "", "", false
	}
	// Only the turn itself is the hook's to decide: working, or ended (idle,
	// done). A hook's needs_input is not proof of a prompt on the screen —
	// Claude Code's idle_prompt notification, a minute after a Stop, reads as
	// needs_input — and the screen is where a prompt is or is not, so for it
	// (and for unknown) the screen decides, as it did before hooks counted.
	switch st {
	case fleet.StateWorking, fleet.StateIdle, fleet.StateDone:
		return st, why, true
	}
	return "", "", false
}

// restFromHook is Rest when the agent's hook has reported its turn.
func (p *Peeker) restFromHook(ctx context.Context, sess fleet.Session, tail []string, hs fleet.State, why, state string, rule int, matched bool) Rest {
	said := fmt.Sprintf("the agent's hook reports %s", hs)
	if why = strings.TrimSpace(why); why != "" {
		said += " (" + why + ")"
	}
	if matched {
		if ss := mapState(state); ss == fleet.StateNeedsInput || ss == fleet.StateLimitReached {
			return Rest{State: ss, Reason: fmt.Sprintf("%s, but harness %s screen rule %d reports %s on the screen, not rest", said, sess.Harness, rule, state)}
		}
	}
	out := Rest{State: hs}
	if hs != fleet.StateIdle && hs != fleet.StateDone {
		out.Reason = said + ", not rest"
		return out
	}
	draft, known := p.box(ctx, sess, tail)
	switch {
	case !known:
		// With the screen's own rules a matched idle rule IS the box; here the
		// hook decided, so the box has to be seen before anything is pasted.
		out.Reason = fmt.Sprintf("%s, but harness %s cannot find the input box on the screen, so hv cannot tell whether somebody is typing there", said, sess.Harness)
	case draft:
		out.Draft = true
		out.Reason = said + ", but its input box holds unsent text: hv will not paste into somebody's draft"
	default:
		out.AtRest = true
		out.Reason = said + " and the screen shows an empty input box"
	}
	return out
}

// draft reports whether the input box holds unsent text, as far as the
// harness can tell; a box it cannot read counts as empty, which is the screen
// path's rule because a matched idle rule has already read the box.
func (p *Peeker) draft(ctx context.Context, sess fleet.Session, tail []string) bool {
	d, known := p.box(ctx, sess, tail)
	return known && d
}

func (p *Peeker) box(ctx context.Context, sess fleet.Session, tail []string) (draft, known bool) {
	var shown []string
	if p.Shown != nil {
		if s, ok := p.Shown(ctx, sess); ok && len(s) == len(tail) {
			shown = s
		}
	}
	return p.Registry.BoxDraft(sess.Harness, tail, shown)
}

// Delivery is what one [Deliverer.Deliver] call did.
type Delivery struct {
	// Rest is the reading that decided whether to deliver at all.
	Rest Rest `json:"rest"`
	// Item is the message delivered, when Delivered is true.
	Item      Item      `json:"item,omitempty"`
	Delivered bool      `json:"delivered"`
	At        time.Time `json:"at,omitempty"`
	// Abandoned is a claim from a previous run that this call wrote off. It is
	// never redelivered; see [Queue].
	Abandoned *Item `json:"abandoned,omitempty"`
	// Pending is how many messages are still queued afterwards.
	Pending int `json:"pending"`
	// Reason says why nothing was delivered, when nothing was.
	Reason string `json:"reason,omitempty"`
}

// Deliverer hands queued messages to agents that have come to rest.
type Deliverer struct {
	Queue  *Queue
	Peeker *Peeker
	Pane   PaneFunc
	Now    func() time.Time
}

func (d *Deliverer) now() time.Time {
	if d != nil && d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// QueueKey is the id a session's queue file is keyed on: Claude Code's
// conversation UUID when it is known, else the fleet id.
//
// The conversation UUID is preferred because it survives a restart of the
// process and of hv itself, which is exactly the case a queue exists for: a
// message queued for a conversation should still be waiting when its agent
// comes back. A "pid:1234" fleet id would be a different session after a
// reboot, and delivering to it would be delivering to a stranger.
func QueueKey(sess fleet.Session) string {
	if sess.SessionID != "" {
		return sess.SessionID
	}
	return sess.ID
}

// Deliver delivers at most ONE queued message to sess, and only if the agent is
// at rest.
//
// The order is the at-most-once guarantee:
//
//  1. settle any claim a crashed run left behind, as abandoned;
//  2. refuse early — nothing queued, not at rest, or no pane — so that nothing
//     is ever claimed that cannot be sent;
//  3. claim the message, which persists "this one is being delivered" BEFORE a
//     byte is written;
//  4. paste the text as one paste and send the harness's submit key once;
//  5. settle the outcome.
//
// One message per call is deliberate: delivering it puts the agent back to
// work, so the next one waits for the next rest. Call it on every fleet
// refresh.
func (d *Deliverer) Deliver(ctx context.Context, sess fleet.Session) (Delivery, error) {
	if d == nil || d.Queue == nil || d.Peeker == nil {
		return Delivery{}, ErrNoRegistry
	}
	key := QueueKey(sess)
	out := Delivery{}

	if it, found, err := d.Queue.Recover(key); err != nil {
		return out, err
	} else if found {
		out.Abandoned = &it
	}

	f, err := d.Queue.Read(key)
	if err != nil {
		return out, err
	}
	out.Pending = len(f.Pending)
	if out.Pending == 0 {
		out.Reason = "nothing queued for this session"
		return out, nil
	}

	rest, err := d.Peeker.Rest(ctx, sess)
	if err != nil {
		return out, err
	}
	out.Rest = rest
	if !rest.AtRest {
		out.Reason = rest.Reason
		return out, nil
	}

	var typist Typist
	if d.Pane != nil {
		if t, ok := d.Pane(sess); ok && t != nil {
			typist = t
		}
	}
	if typist == nil {
		return out, fmt.Errorf("deliver to %q: %w", sess.ID, ErrNoPane)
	}

	// The manifest's own [input] block decides whether this message can be
	// typed at all, and the check runs BEFORE the claim: a refusal here must
	// leave the message pending, because a claim is never retried.
	plan := planFor(d.Peeker.Registry, sess.Harness)
	if err := plan.check(typist, f.Pending[0].Text); err != nil {
		return out, fmt.Errorf("deliver to %q: %w", sess.ID, err)
	}

	item, ok, err := d.Queue.Claim(key)
	if errors.Is(err, ErrClaimInFlight) {
		// Not a fault: another deliverer has this session. One claim at a time
		// is the guarantee, so this pass simply does nothing.
		out.Reason = err.Error()
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if !ok {
		out.Reason = "nothing queued for this session"
		return out, nil
	}

	// Re-check the item that was actually claimed, not the one the pre-check
	// read: between the two, a concurrent deliverer may have taken the head of
	// the queue, so the claimed message is not provably the one already
	// validated. A failure here is settled as failed rather than requeued,
	// because the claim is on disk and at-most-once forbids a retry.
	if err := plan.check(typist, item.Text); err != nil {
		detail := fmt.Sprintf("refused after the message was claimed: %v", err)
		if serr := d.Queue.Settle(key, item.ID, OutcomeFailed, detail); serr != nil {
			return out, fmt.Errorf("deliver to %q: %w (and settling it failed: %v)", sess.ID, err, serr)
		}
		return out, fmt.Errorf("deliver to %q: %w", sess.ID, err)
	}

	if err := plan.typeInto(typist, item.Text); err != nil {
		// Settled as failed, never requeued: an error out of a half-written
		// paste does not prove the agent received nothing.
		detail := fmt.Sprintf("delivery failed after the message was claimed: %v", err)
		if serr := d.Queue.Settle(key, item.ID, OutcomeFailed, detail); serr != nil {
			return out, fmt.Errorf("deliver to %q: %w (and settling it failed: %v)", sess.ID, err, serr)
		}
		return out, fmt.Errorf("deliver to %q: %w", sess.ID, err)
	}

	at := d.now()
	if err := d.Queue.Settle(key, item.ID, OutcomeDelivered, "typed into the pane as one paste, then the harness's submit key"); err != nil {
		// The message IS delivered; the record of it is what failed. Say so
		// rather than pretending it was not sent, because the dangerous
		// reading of this error is "retry".
		return Delivery{Rest: rest, Item: item, Delivered: true, At: at, Abandoned: out.Abandoned, Pending: out.Pending - 1},
			fmt.Errorf("deliver to %q: the message was delivered but recording it failed: %w", sess.ID, err)
	}
	out.Item = item
	out.Delivered = true
	out.At = at
	out.Pending--
	return out, nil
}
