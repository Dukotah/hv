package agentapi

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Condition is what [API.Wait] waits for.
type Condition string

// Conditions.
const (
	// ForWaiting: the agent is blocked on a human (needs_input, limit_reached).
	ForWaiting Condition = "waiting"
	// ForIdle: the agent finished its turn and sits at its prompt (idle, done).
	ForIdle Condition = "idle"
	// ForDone: the agent's process has ended, or its session is gone.
	ForDone Condition = "done"
	// ForStopped: any of the three above — the agent is no longer working.
	// This is the one an orchestrator usually wants.
	ForStopped Condition = "stopped"
	// ForAnyChange: the agent's state differs from what it was when the wait
	// began. Always edge-triggered.
	ForAnyChange Condition = "any-change"
	// ForNeedsInput and ForLimitReached are the two states `waiting` covers,
	// one at a time: the agent's state is exactly this (#109: `hv wait -h`
	// showed `-for needs_input`, which was refused).
	ForNeedsInput   Condition = Condition(StateNeedsInput)
	ForLimitReached Condition = Condition(StateLimitReached)
)

// Conditions lists every condition, for help text and validation.
func Conditions() []Condition {
	return []Condition{ForWaiting, ForIdle, ForDone, ForStopped, ForAnyChange, ForNeedsInput, ForLimitReached}
}

// ParseCondition validates a condition name.
func ParseCondition(s string) (Condition, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ForStopped, nil
	}
	for _, c := range Conditions() {
		if string(c) == s {
			return c, nil
		}
	}
	names := make([]string, 0, len(Conditions()))
	for _, c := range Conditions() {
		names = append(names, string(c))
	}
	return "", fmt.Errorf("%w: unknown condition %q (want %s)", ErrBadInput, s, strings.Join(names, ", "))
}

// Holds reports whether a state satisfies a level condition. any-change has no
// level form and always reports false here.
func (c Condition) Holds(state string) bool {
	switch c {
	case ForWaiting:
		return state == StateNeedsInput || state == StateLimitReached
	case ForIdle:
		return state == StateIdle || state == StateDone
	case ForDone:
		return state == StateExited || state == StateGone
	case ForStopped:
		return ForWaiting.Holds(state) || ForIdle.Holds(state) || ForDone.Holds(state)
	case ForNeedsInput, ForLimitReached:
		return state == string(c)
	}
	return false
}

// WaitOptions shapes [API.Wait].
type WaitOptions struct {
	// Refs are the agents to watch. Empty means every agent, including ones
	// that appear while waiting.
	Refs []string
	For  Condition
	// Timeout bounds the wait; 0 means no limit (the context still applies).
	Timeout time.Duration
	// Interval is the poll interval; 0 means 500ms.
	Interval time.Duration
	// Edge ignores an agent that already satisfies the condition when the wait
	// begins: it must first be seen NOT satisfying it. Use it to wait for the
	// NEXT time something happens.
	Edge bool
	// Settle requires the condition to hold on every poll for at least this
	// long before it counts, so a state the agent passes through for an
	// instant does not end the wait. 0 matches on the first poll it holds.
	Settle time.Duration
}

// WaitResult says which agent matched and why.
type WaitResult struct {
	Schema    int       `json:"schema"`
	Condition Condition `json:"condition"`
	Matched   bool      `json:"matched"`
	TimedOut  bool      `json:"timedOut"`
	// Agent is the agent that matched (the first in name order when several
	// matched on the same poll). Absent on a timeout.
	Agent *Agent `json:"agent,omitempty"`
	// Previous is the state the matching agent was last seen in before it
	// matched, "" when it matched on the first look or had just appeared.
	Previous  string `json:"previous"`
	ElapsedMS int64  `json:"elapsedMs"`
	// Agents is every watched agent as last seen.
	Agents []Agent `json:"agents"`
}

// Wait blocks until one of the watched agents satisfies the condition, the
// timeout passes ([ErrTimeout], with the last readings in the result), or ctx
// ends.
//
// It is level-triggered unless Edge is set: an agent already waiting satisfies
// `waiting` at once. That is right for "is anything waiting on me?", and wrong
// right after typing into an agent that has not started working yet — use
// [SendOptions].Confirm (which `hv send` does by default) or Edge for that.
func (a *API) Wait(ctx context.Context, o WaitOptions) (WaitResult, error) {
	cond := o.For
	if cond == "" {
		cond = ForStopped
	}
	if _, err := ParseCondition(string(cond)); err != nil {
		return WaitResult{Schema: Schema, Condition: cond}, err
	}
	interval := o.Interval
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	start := a.now()
	res := WaitResult{Schema: Schema, Condition: cond, Agents: []Agent{}}
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}

	// Named agents are resolved ONCE, to ids: a name that later resolves to a
	// different session (the old one killed, a new one started under the same
	// name) is a different agent and must read as the old one gone.
	var ids []string
	if len(o.Refs) > 0 {
		list, err := a.Conn.ListSessions(ctx)
		if err != nil {
			return res, err
		}
		seen := map[string]bool{}
		for _, ref := range o.Refs {
			s, err := Resolve(list, ref)
			if err != nil {
				return res, err
			}
			if !seen[s.ID] {
				seen[s.ID] = true
				ids = append(ids, s.ID)
			}
		}
	}

	tracks := map[string]*waitTrack{}
	first := true
	for {
		agents, err := a.observe(ctx, ids)
		if err != nil {
			if ctx.Err() != nil {
				return a.timedOut(res, tracks2agents(tracks), start, ctx)
			}
			return res, err
		}
		// Agents that were watched and have vanished are gone.
		present := map[string]bool{}
		for _, ag := range agents {
			present[ag.ID] = true
		}
		for id, tr := range tracks {
			if !present[id] && tr.last != StateGone {
				g := tr.agent
				g.State, g.Bucket, g.Source = StateGone, BucketExited, SourceNone
				g.Why = "the session no longer exists"
				agents = append(agents, g)
			}
		}
		sortAgents(agents)

		var hit *Agent
		prev := ""
		for i := range agents {
			ag := agents[i]
			tr, known := tracks[ag.ID]
			if !known {
				tr = &waitTrack{}
				tracks[ag.ID] = tr
			}
			now := a.now()
			var match bool
			if cond == ForAnyChange {
				// An unknown reading is a screen no rule could read — often a
				// TUI mid-redraw — not a change of state, so it neither
				// matches nor moves the baseline. An agent that appears after
				// the wait began is a change; one present at the first look is
				// the baseline.
				if ag.State == StateUnknown && known {
					tr.agent = ag
					continue
				}
				match = (known && tr.last != ag.State) || (!known && !first)
			} else {
				holds := cond.Holds(ag.State)
				if !holds {
					tr.outside = true
					tr.since = time.Time{}
				} else if tr.since.IsZero() {
					tr.since = now
				}
				match = holds && (!o.Edge || tr.outside) && now.Sub(tr.since) >= o.Settle
			}
			p := tr.last
			if known && p != ag.State && ag.State != StateUnknown {
				tr.changed = now
			}
			if ag.LastChange.IsZero() && !tr.changed.IsZero() {
				ag.setSince(tr.changed, now)
				agents[i] = ag
			}
			tr.last, tr.agent = ag.State, ag
			if match && hit == nil {
				hit, prev = &agents[i], p
			}
		}
		if hit != nil {
			res.Matched, res.Agent, res.Previous = true, hit, prev
			res.Agents = tracks2agents(tracks)
			res.ElapsedMS = a.now().Sub(start).Milliseconds()
			return res, nil
		}
		first = false

		// Named agents that are all gone can never be waiting or idle again:
		// say so now rather than sleep until the timeout.
		if len(ids) > 0 && (cond == ForWaiting || cond == ForIdle) {
			allGone := true
			for _, id := range ids {
				if tr, ok := tracks[id]; !ok || tr.last != StateGone {
					allGone = false
					break
				}
			}
			if allGone {
				res.Agents = tracks2agents(tracks)
				res.ElapsedMS = a.now().Sub(start).Milliseconds()
				return res, fmt.Errorf("%w: every agent being waited for is gone, so it can never be %s", ErrNotFound, cond)
			}
		}

		select {
		case <-ctx.Done():
			return a.timedOut(res, tracks2agents(tracks), start, ctx)
		case <-time.After(interval):
		}
	}
}

func (a *API) timedOut(res WaitResult, agents []Agent, start time.Time, ctx context.Context) (WaitResult, error) {
	res.Agents = agents
	res.ElapsedMS = a.now().Sub(start).Milliseconds()
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		return res, fmt.Errorf("%w after %s waiting for %s", ErrTimeout, time.Duration(res.ElapsedMS)*time.Millisecond, res.Condition)
	}
	return res, ctx.Err()
}

// waitTrack is one watched agent across polls.
type waitTrack struct {
	last    string    // last state seen
	outside bool      // seen NOT satisfying the condition
	since   time.Time // when the condition began holding without a break
	// changed is when this wait saw the state change, zero until it has:
	// the honest LastChange for an agent no source dates.
	changed time.Time
	agent   Agent
}

func tracks2agents(m map[string]*waitTrack) []Agent {
	out := make([]Agent, 0, len(m))
	for _, t := range m {
		out = append(out, t.agent)
	}
	sortAgents(out)
	return out
}

// observe reads the watched agents (all of them when ids is empty). A watched
// id that is not in the session list is simply absent: the caller turns that
// into StateGone.
func (a *API) observe(ctx context.Context, ids []string) ([]Agent, error) {
	list, err := a.Conn.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	hooks := a.hooks(ctx)
	out := make([]Agent, 0, len(list))
	for _, s := range list {
		if len(ids) > 0 && !want[s.ID] {
			continue
		}
		out = append(out, a.read(ctx, s, hooks, 0).agent)
	}
	// A context that ended mid-read turned some readings into "unknown"
	// because a fetch failed, not because the agent changed: discard them.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
