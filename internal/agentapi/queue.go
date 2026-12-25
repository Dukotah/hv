package agentapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/respond"
)

// Queued messages (issue #53).
//
// `hv send -queue` holds a message for an agent that is not at rest, and the
// daemon's watcher delivers it, as one paste and one submit, the first time it
// reads the agent at rest with an empty input box. internal/respond owns the
// queue files and the delivery order; this file maps agents onto them.
//
// Delivery is at most once (respond.Queue): a message is claimed on disk
// before a byte is typed and never retried. One that cannot be delivered —
// its agent exited, its session closed, hv stopped mid-paste — is settled
// with an outcome that `hv queue` shows, never dropped silently.

// QueueKey is the queue file an agent's messages live in: its session id and
// the pid of its agent process. The pid is part of it because session ids
// are reused after a daemon restart, and a message queued for one agent must
// never be delivered to whatever later got the same id.
func QueueKey(ag Agent) (string, bool) {
	if ag.ID == "" || ag.PID <= 0 {
		return "", false
	}
	return fmt.Sprintf("%s-%d", ag.ID, ag.PID), true
}

// AgentQueue is one agent's queue, as `hv queue -json` prints it.
type AgentQueue struct {
	// Agent is nil when the session the messages were queued for is gone.
	Agent   *Agent           `json:"agent,omitempty"`
	Key     string           `json:"key"`
	Pending []respond.Item   `json:"pending"`
	Claimed *respond.Claim   `json:"claimed,omitempty"`
	History []respond.Record `json:"history,omitempty"`
}

// QueueDoc is `hv queue -json`.
type QueueDoc struct {
	Schema int          `json:"schema"`
	Queues []AgentQueue `json:"queues"`
}

// ErrNoQueue is returned for a queue operation on an API with no Queue.
var ErrNoQueue = errors.New("this hv has no message queue configured")

// queuedCount is how many messages are held for an agent, a claim in flight
// included.
func (a *API) queuedCount(ag Agent) int {
	if a.Queue == nil {
		return 0
	}
	key, ok := QueueKey(ag)
	if !ok {
		return 0
	}
	f, err := a.Queue.Read(key)
	if err != nil {
		return 0
	}
	n := len(f.Pending)
	if f.Claimed != nil {
		n++
	}
	return n
}

// hold queues text for the agent in r instead of typing it. The paste gate is
// checked now, against the modes the pane has now, so a message that could
// never be typed is refused rather than held; the deliverer checks it again.
func (a *API) hold(r reading, t *paneTypist, msg string, rest respond.Rest, out *SendResult) error {
	key, ok := QueueKey(r.agent)
	if !ok {
		return fmt.Errorf("%w: %s has no process id to key a queue on", ErrRefused, r.agent.Name)
	}
	if r.agent.Harness == "" {
		return fmt.Errorf("%w: no harness manifest identifies %s, so hv could never tell when it is at rest to deliver a queued message", ErrRefused, r.agent.Name)
	}
	if err := respond.CheckTyping(a.registry(), r.agent.Harness, t, msg); err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	it, err := a.Queue.Add(key, msg, "")
	if err != nil {
		return err
	}
	pending, _ := a.Queue.Pending(key)
	out.Queued, out.QueueID, out.Pending, out.Bytes = true, it.ID, len(pending), len(msg)
	out.Rest = rest.Reason
	return nil
}

// Queued returns the queues of the named agents, or of every agent and every
// queue left behind by a session that is gone when refs is empty.
func (a *API) Queued(ctx context.Context, refs []string) (QueueDoc, error) {
	doc := QueueDoc{Schema: Schema, Queues: []AgentQueue{}}
	if a.Queue == nil {
		return doc, ErrNoQueue
	}
	if len(refs) > 0 {
		for _, ref := range refs {
			ag, err := a.Status(ctx, ref)
			if err != nil {
				return doc, err
			}
			q, err := a.agentQueue(ag)
			if err != nil {
				return doc, err
			}
			doc.Queues = append(doc.Queues, q)
		}
		return doc, nil
	}
	agents, err := a.List(ctx)
	if err != nil {
		return doc, err
	}
	byKey := map[string]Agent{}
	for _, ag := range agents {
		if k, ok := QueueKey(ag); ok {
			byKey[k] = ag
		}
	}
	keys, lerr := a.Queue.Sessions()
	for _, k := range keys {
		f, err := a.Queue.Read(k)
		if err != nil {
			lerr = errors.Join(lerr, err)
			continue
		}
		q := AgentQueue{Key: k, Pending: nonNilItems(f.Pending), Claimed: f.Claimed, History: f.History}
		if ag, ok := byKey[k]; ok {
			q.Agent = &ag
		}
		doc.Queues = append(doc.Queues, q)
	}
	sort.SliceStable(doc.Queues, func(i, j int) bool {
		ni, nj := queueName(doc.Queues[i]), queueName(doc.Queues[j])
		if ni != nj {
			return ni < nj
		}
		return doc.Queues[i].Key < doc.Queues[j].Key
	})
	return doc, lerr
}

func queueName(q AgentQueue) string {
	if q.Agent != nil {
		return q.Agent.Name
	}
	return "~" + q.Key // gone sessions last
}

func nonNilItems(in []respond.Item) []respond.Item {
	if in == nil {
		return []respond.Item{}
	}
	return in
}

func (a *API) agentQueue(ag Agent) (AgentQueue, error) {
	key, ok := QueueKey(ag)
	if !ok {
		return AgentQueue{Agent: &ag, Pending: []respond.Item{}}, nil
	}
	f, err := a.Queue.Read(key)
	if err != nil {
		return AgentQueue{}, err
	}
	return AgentQueue{Agent: &ag, Key: key, Pending: nonNilItems(f.Pending), Claimed: f.Claimed, History: f.History}, nil
}

// CancelQueued takes back held messages for an agent: the one with id, or
// every pending one when id is "all". A message already claimed for delivery
// cannot be cancelled: its bytes may be in the agent.
func (a *API) CancelQueued(ctx context.Context, ref, id string) ([]respond.Item, error) {
	if a.Queue == nil {
		return nil, ErrNoQueue
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: name the queued message to cancel, or all", ErrBadInput)
	}
	ag, err := a.Status(ctx, ref)
	if err != nil {
		return nil, err
	}
	key, ok := QueueKey(ag)
	if !ok {
		return nil, fmt.Errorf("%w: nothing is queued for %s", ErrNotFound, ag.Name)
	}
	pending, err := a.Queue.Pending(key)
	if err != nil {
		return nil, err
	}
	var targets []respond.Item
	for _, it := range pending {
		if id == "all" || it.ID == id {
			targets = append(targets, it)
		}
	}
	if len(targets) == 0 {
		if id == "all" {
			return nil, nil
		}
		return nil, a.notHeld(key, id, ag.Name)
	}
	var out []respond.Item
	for _, it := range targets {
		if err := a.Queue.Cancel(key, it.ID); err != nil {
			if errors.Is(err, respond.ErrNotQueued) {
				continue // claimed for delivery between the read and now
			}
			return out, err
		}
		out = append(out, it)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: message %s was claimed for delivery before it could be cancelled", ErrRefused, id)
	}
	return out, nil
}

// notHeldError is a cancel of a message that is not held. It is
// [ErrNotFound] to errors.Is (exit 3, as documented), but its text does not
// start with "no such agent": the agent exists, only the message is gone
// (#109).
type notHeldError struct{ msg string }

func (e *notHeldError) Error() string { return e.msg }
func (e *notHeldError) Unwrap() error { return ErrNotFound }

// notHeld says what became of message id, from the queue's history when it is
// still there.
func (a *API) notHeld(key, id, agent string) error {
	if f, err := a.Queue.Read(key); err == nil {
		if f.Claimed != nil && f.Claimed.Item.ID == id {
			return &notHeldError{fmt.Sprintf("message %s is no longer held for %s: it is being typed into the agent now", id, agent)}
		}
		for i := len(f.History) - 1; i >= 0; i-- {
			r := f.History[i]
			if r.Item.ID != id {
				continue
			}
			msg := fmt.Sprintf("message %s is no longer held for %s: it was %s", id, agent, r.Outcome)
			if r.Detail != "" {
				msg += " (" + r.Detail + ")"
			}
			return &notHeldError{msg}
		}
	}
	return &notHeldError{fmt.Sprintf("message %s is not held for %s: it was never queued, or it settled too long ago to remember (hv queue %s lists what is held and what became of the last few)", id, agent, agent)}
}

// QueueEvent is what [API.DeliverQueued] did for one queue.
type QueueEvent struct {
	Key   string
	Agent string // the agent's name, "" for a gone session
	// Delivered is the message typed into the agent, if one was.
	Delivered *respond.Item
	// Abandoned is a claim a stopped hv left behind, written off.
	Abandoned *respond.Item
	// Dropped are messages settled undelivered because the agent is gone.
	Dropped []respond.Item
	Err     error
}

// DeliverQueued runs one delivery pass over every queue: an agent at rest gets
// its oldest held message, one at most; the messages of an agent that has
// exited, or of a session that no longer exists, are settled undelivered.
// agents is the daemon's full list as read at asOf; a message queued after
// asOf is never written off on the strength of that older list.
//
// It is the daemon watcher's job, every couple of seconds. It returns only
// queues where something happened.
func (a *API) DeliverQueued(ctx context.Context, agents []Agent, asOf time.Time) []QueueEvent {
	if a.Queue == nil {
		return nil
	}
	keys, err := a.Queue.Sessions()
	var out []QueueEvent
	if err != nil {
		out = append(out, QueueEvent{Err: err})
	}
	if len(keys) == 0 {
		return out
	}
	live := map[string]Agent{}
	for _, ag := range agents {
		if k, ok := QueueKey(ag); ok {
			live[k] = ag
		}
	}
	for _, k := range keys {
		ag, ok := live[k]
		var ev QueueEvent
		switch {
		case !ok || ag.Exited:
			ev = a.dropQueue(k, ag, ok, asOf)
		default:
			ev = a.deliverOne(ctx, k, ag)
		}
		if ev.Delivered != nil || ev.Abandoned != nil || len(ev.Dropped) > 0 || ev.Err != nil {
			out = append(out, ev)
		}
	}
	return out
}

func (a *API) dropQueue(key string, ag Agent, known bool, asOf time.Time) QueueEvent {
	ev := QueueEvent{Key: key}
	why := "the session it was queued for no longer exists, so it was never typed"
	if known {
		ev.Agent = ag.Name
		why = "the agent exited before it was at rest, so it was never typed"
	}
	if it, found, err := a.Queue.Recover(key); err != nil {
		ev.Err = err
		return ev
	} else if found {
		ev.Abandoned = &it
	}
	dropped, err := a.Queue.Drop(key, asOf, why)
	ev.Dropped, ev.Err = dropped, err
	return ev
}

func (a *API) deliverOne(ctx context.Context, key string, ag Agent) QueueEvent {
	ev := QueueEvent{Key: key, Agent: ag.Name}
	f, err := a.Queue.Read(key)
	if err != nil {
		ev.Err = err
		return ev
	}
	if len(f.Pending) == 0 && f.Claimed == nil {
		return ev
	}
	// A fresh reading: the list the watcher passed in may be two seconds old,
	// and a message is typed only on what the screen shows now.
	r, err := a.readRef(ctx, ag.ID, 0)
	if err != nil {
		ev.Err = err
		return ev
	}
	if r.agent.PID != ag.PID || r.agent.Exited || r.snap == nil {
		return ev // the next pass sees what changed
	}
	pk := a.menuPeeker(r)
	pk.Turn = hookTurn(r.agent)
	t := &paneTypist{c: a.Conn, ctx: ctx, sid: r.agent.ID, pid: r.agent.PaneID, modes: r.snap.Modes}
	d := &respond.Deliverer{
		Queue:  a.Queue,
		Peeker: pk,
		Pane:   func(fleet.Session) (respond.Typist, bool) { return t, true },
		Now:    a.Now,
	}
	got, err := d.Deliver(ctx, fleet.Session{ID: key, Harness: r.agent.Harness})
	ev.Abandoned, ev.Err = got.Abandoned, err
	if got.Delivered {
		it := got.Item
		ev.Delivered = &it
	}
	return ev
}
