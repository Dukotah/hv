package agentapi

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/respond"
)

// cursorSettle bounds how long [API.Choose] waits to see a menu's cursor land
// on the option it moved to before it gives up without pressing enter.
const cursorSettle = 2 * time.Second

// Choose answers the menu on an agent's screen with the option whose label is
// label (issue #37).
//
// It exists for menus a number cannot answer: Claude Code's folder-trust
// dialog lists "No, exit" and "Yes, I trust this folder" with no numbers and
// the cursor on No, so `send -force <agent> 2` is refused. The caller names
// the option, whole (case aside); nothing is ever picked by default or by
// prefix. That naming is the explicit step: trusting a folder lets the agent
// run code from it, and hv will not decide that for anyone.
//
// On a numbered menu the option's key is pressed, exactly as a forced option
// number does. On a cursor menu ([respond.CursorMenu]) the arrow keys move the
// cursor to the option, the screen is read again, and enter is pressed only
// once the cursor is seen on the named option with the menu otherwise
// unchanged. If it is not seen within cursorSettle, enter is not pressed and
// the error says the cursor was moved.
//
// It refuses, typing nothing, unless the agent's screen is a blocked prompt
// that its manifest offers answers for, and the named option is on it.
func (a *API) Choose(ctx context.Context, ref, label string, o SendOptions) (SendResult, error) {
	out := SendResult{Schema: Schema}
	if strings.TrimSpace(label) == "" {
		return out, fmt.Errorf("%w: name the option to choose by its label", ErrBadInput)
	}
	r, err := a.readRef(ctx, ref, 0)
	if err != nil {
		return out, err
	}
	out.Agent = r.agent
	if r.agent.Exited {
		return out, fmt.Errorf("%w: %s has exited; there is nothing to answer", ErrRefused, r.agent.Name)
	}
	if r.snap == nil {
		return out, fmt.Errorf("%w: %s", ErrRefused, r.agent.Why)
	}
	pk, sess := a.menuPeeker(r), fleet.Session{ID: r.agent.ID, Harness: r.agent.Harness, State: fleet.State(r.agent.State)}
	peek, err := pk.Peek(ctx, sess)
	if err != nil {
		return out, err
	}
	out.Rest = peek.Reason
	if !peek.Blocked || peek.Source != respond.SourceScreen || !peek.Answerable() {
		return out, fmt.Errorf("%w: %s is not on a menu hv can answer: %s — nothing was typed", ErrRefused, r.agent.Name, peek.Reason)
	}
	t := &paneTypist{c: a.Conn, ctx: ctx, sid: r.agent.ID, pid: r.agent.PaneID, modes: r.snap.Modes}

	if len(peek.Options) > 0 {
		opt, ok := respond.FindOption(peek.Options, label)
		if !ok {
			return out, fmt.Errorf("%w: %s's menu has no option %q; it offers %s — nothing was typed", ErrRefused, r.agent.Name, label, respond.Labels(peek.Options))
		}
		answered, err := a.answerOption(ctx, r, pk, t, opt.Number, &out, o)
		if err != nil {
			return out, err
		}
		if !answered {
			return out, fmt.Errorf("%w: %s's menu lists %q but its manifest offers no key for it — nothing was typed", ErrRefused, r.agent.Name, label)
		}
		return out, nil
	}

	menu := respond.CursorMenu(peek.Lines)
	if menu == nil {
		return out, fmt.Errorf("%w: %s is blocked but hv cannot read the options on its screen (%s) — nothing was typed; answer it in the pane", ErrRefused, r.agent.Name, peek.Reason)
	}
	target, ok := respond.FindOption(menu, label)
	if !ok {
		return out, fmt.Errorf("%w: %s's menu has no option %q; it offers %s — nothing was typed", ErrRefused, r.agent.Name, label, respond.Labels(menu))
	}
	moves, ok := respond.MenuMoves(menu, target)
	if !ok {
		return out, fmt.Errorf("%w: %s's menu shows no cursor — nothing was typed", ErrRefused, r.agent.Name)
	}
	if len(moves) > 0 {
		if err := respond.SendKeys(t, moves); err != nil {
			return out, fmt.Errorf("%w: %w (some arrow keys may have reached the agent; enter was not pressed)", ErrDelivery, err)
		}
		out.Keys = append(out.Keys, moves...)
		if err := a.awaitCursor(ctx, r, menu, target); err != nil {
			return out, fmt.Errorf("pressed %s on %s's menu, but %w; enter was NOT pressed, so nothing was chosen — peek before trying again", strings.Join(moves, " "), r.agent.Name, err)
		}
	}
	if err := respond.SendKeys(t, []string{"enter"}); err != nil {
		return out, fmt.Errorf("%w: %w (the answer may have reached the agent; not retried)", ErrDelivery, err)
	}
	out.Keys = append(out.Keys, "enter")
	out.Sent, out.Answered = true, true
	if o.Confirm > 0 {
		out.StateAfter, out.Confirmed = a.confirmLeft(ctx, r.info.ID, fleet.StateNeedsInput, o)
	}
	return out, nil
}

// menuPeeker is a respond.Peeker over one reading's screen.
func (a *API) menuPeeker(r reading) *respond.Peeker {
	lines, shown := r.lines, r.shown
	return &respond.Peeker{
		Registry: a.registry(),
		Screen:   func(context.Context, fleet.Session) ([]string, bool) { return lines, len(lines) > 0 },
		Shown:    func(context.Context, fleet.Session) ([]string, bool) { return shown, len(shown) > 0 },
	}
}

// errCursorElsewhere is awaitCursor's verdict when the screen never showed the
// cursor on the target.
var errCursorElsewhere = errors.New("the cursor was not seen on the option")

// awaitCursor re-reads the agent's screen until its cursor menu is the same
// menu with the cursor on target, or cursorSettle passes. The same process
// must still be in the pane: a menu read off a restarted agent is not the one
// the keys were worked out for.
func (a *API) awaitCursor(ctx context.Context, r reading, menu []respond.Option, target respond.Option) error {
	want := make([]respond.Option, len(menu))
	for i, o := range menu {
		o.Selected = o.Number == target.Number
		want[i] = o
	}
	end := a.now().Add(cursorSettle)
	last := "nothing readable"
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (%v)", errCursorElsewhere, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
		r2, err := a.readRef(ctx, r.info.ID, 0)
		if err == nil && r2.snap != nil && r2.agent.PID == r.agent.PID {
			p2, perr := a.menuPeeker(r2).Peek(ctx, fleet.Session{ID: r2.agent.ID, Harness: r2.agent.Harness, State: fleet.State(r2.agent.State)})
			if perr == nil && p2.Blocked {
				got := respond.CursorMenu(p2.Lines)
				if reflect.DeepEqual(got, want) {
					return nil
				}
				if got != nil {
					last = "a menu of " + respond.Labels(got)
					for _, o := range got {
						if o.Selected {
							last = fmt.Sprintf("the cursor on %q", o.Label)
						}
					}
				}
			}
		}
		if !a.now().Before(end) {
			return fmt.Errorf("%w %q within %s (last seen: %s)", errCursorElsewhere, target.Label, cursorSettle, last)
		}
	}
}
