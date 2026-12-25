package agentapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/respond"
)

// queueAPI is one Claude agent showing snap, with a queue in a temp dir. The
// queue never lives in the real cache dir: live agents' queues are there.
func queueAPI(t *testing.T, snap *pane.Snapshot) (*API, *screenConn) {
	t.Helper()
	api, c := claudeAPI(snap)
	api.Queue = &respond.Queue{Dir: t.TempDir()}
	return api, c
}

func pendingFor(t *testing.T, api *API) []respond.Item {
	t.Helper()
	ag, err := api.Status(context.Background(), "pt-alpha")
	if err != nil {
		t.Fatal(err)
	}
	key, _ := QueueKey(ag)
	p, err := api.Queue.Pending(key)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func withBracketedPaste(s *pane.Snapshot) *pane.Snapshot {
	s.Modes.BracketedPaste = true
	return s
}

// Issue #53: a message for a working agent is held, nothing is typed, and the
// daemon's pass delivers it once, as one paste and one submit, the first time
// the agent is at rest with an empty box.
func TestQueueHoldsForABusyAgentAndDeliversOnceAtRest(t *testing.T) {
	api, c := queueAPI(t, withBracketedPaste(claudeBusyLooking()))
	res, err := api.Send(context.Background(), "pt-alpha", "now push the branch\nand open a PR", SendOptions{Queue: true})
	if err != nil {
		t.Fatalf("Send -queue: %v", err)
	}
	if !res.Queued || res.QueueID == "" || res.Pending != 1 || res.Sent {
		t.Fatalf("res = %+v, want the message held", res)
	}
	if len(c.pastes) != 0 || len(c.keys) != 0 {
		t.Fatalf("typed into a working agent: %q %v", c.pastes, c.keys)
	}
	if ag, _ := api.Status(context.Background(), "pt-alpha"); ag.Queued != 1 {
		t.Fatalf("Agent.Queued = %d, want 1", ag.Queued)
	}

	// Still working: a pass delivers nothing.
	agents, _ := api.List(context.Background())
	if evs := api.DeliverQueued(context.Background(), agents, time.Now()); len(evs) != 0 {
		t.Fatalf("events while working: %+v", evs)
	}
	if len(c.pastes) != 0 {
		t.Fatal("delivered to a working agent")
	}

	// The turn ends.
	c.snap = withBracketedPaste(claudeIdleWith("", pane.Style{}))
	agents, _ = api.List(context.Background())
	evs := api.DeliverQueued(context.Background(), agents, time.Now())
	if len(evs) != 1 || evs[0].Delivered == nil || evs[0].Delivered.ID != res.QueueID || evs[0].Err != nil {
		t.Fatalf("events = %+v, want the held message delivered", evs)
	}
	if len(c.pastes) != 1 || string(c.pastes[0]) != "now push the branch\nand open a PR" {
		t.Fatalf("pastes = %q, want exactly one paste of the whole message", c.pastes)
	}
	if got := keyCodes(c.keys); len(got) != 1 || got[0] != "enter" {
		t.Fatalf("keys = %v, want one submit", got)
	}

	// At most once: the next pass, on the same idle screen, types nothing.
	agents, _ = api.List(context.Background())
	api.DeliverQueued(context.Background(), agents, time.Now())
	if len(c.pastes) != 1 || len(c.keys) != 1 {
		t.Fatalf("delivered twice: %q %v", c.pastes, c.keys)
	}
	doc, err := api.Queued(context.Background(), []string{"pt-alpha"})
	if err != nil || len(doc.Queues) != 1 || len(doc.Queues[0].Pending) != 0 {
		t.Fatalf("Queued = %+v %v", doc, err)
	}
	h := doc.Queues[0].History
	if len(h) != 1 || h[0].Outcome != respond.OutcomeDelivered {
		t.Fatalf("history = %+v, want one delivered record", h)
	}
}

func TestQueueToAnAgentAtRestDeliversNow(t *testing.T) {
	api, c := queueAPI(t, claudeIdleWith("", pane.Style{}))
	res, err := api.Send(context.Background(), "pt-alpha", "run the tests", SendOptions{Queue: true})
	if err != nil {
		t.Fatalf("Send -queue: %v", err)
	}
	if res.Queued || !res.Sent || len(c.pastes) != 1 {
		t.Fatalf("res = %+v pastes %q, want it typed now", res, c.pastes)
	}
	if p := pendingFor(t, api); len(p) != 0 {
		t.Fatalf("pending = %+v", p)
	}
}

// A message never overtakes an older one: with one held, a new one is held
// too even if the agent is at rest at that moment.
func TestQueueKeepsOrder(t *testing.T) {
	api, c := queueAPI(t, claudeBusyLooking())
	first, _ := api.Send(context.Background(), "pt-alpha", "first", SendOptions{Queue: true})
	c.snap = claudeIdleWith("", pane.Style{})
	second, err := api.Send(context.Background(), "pt-alpha", "second", SendOptions{Queue: true})
	if err != nil || !second.Queued || second.Pending != 2 {
		t.Fatalf("second = %+v %v, want it held behind the first", second, err)
	}
	if len(c.pastes) != 0 {
		t.Fatal("typed out of order")
	}
	agents, _ := api.List(context.Background())
	evs := api.DeliverQueued(context.Background(), agents, time.Now())
	if len(evs) != 1 || evs[0].Delivered == nil || evs[0].Delivered.ID != first.QueueID {
		t.Fatalf("events = %+v, want the first message first", evs)
	}
}

// The paste gate holds for a queued message: one that could only be typed a
// line at a time is refused, not held.
func TestQueueRefusesWhatThePasteGateRefuses(t *testing.T) {
	api, c := queueAPI(t, claudeBusyLooking()) // bracketed paste off
	_, err := api.Send(context.Background(), "pt-alpha", "line one\nline two", SendOptions{Queue: true})
	if !errors.Is(err, ErrRefused) || !errors.Is(err, respond.ErrNoBracketedPaste) {
		t.Fatalf("err = %v, want a paste-gate refusal", err)
	}
	if p := pendingFor(t, api); len(p) != 0 || len(c.pastes) != 0 {
		t.Fatalf("held or typed anyway: %+v %q", p, c.pastes)
	}

	// Held while bracketed paste was on, then the pane turns it off: the
	// message stays held and nothing is typed.
	c.snap = withBracketedPaste(claudeBusyLooking())
	if _, err := api.Send(context.Background(), "pt-alpha", "line one\nline two", SendOptions{Queue: true}); err != nil {
		t.Fatal(err)
	}
	c.snap = claudeIdleWith("", pane.Style{})
	agents, _ := api.List(context.Background())
	evs := api.DeliverQueued(context.Background(), agents, time.Now())
	if len(evs) != 1 || !errors.Is(evs[0].Err, respond.ErrNoBracketedPaste) || len(c.pastes) != 0 {
		t.Fatalf("events = %+v pastes %q", evs, c.pastes)
	}
	if p := pendingFor(t, api); len(p) != 1 {
		t.Fatalf("pending = %+v, want the message still held", p)
	}
}

func TestQueueRefusesForceAndNoSubmit(t *testing.T) {
	api, _ := queueAPI(t, claudeBusyLooking())
	for _, o := range []SendOptions{{Queue: true, Force: true}, {Queue: true, NoSubmit: true}} {
		if _, err := api.Send(context.Background(), "pt-alpha", "x", o); !errors.Is(err, ErrBadInput) {
			t.Fatalf("%+v: err = %v, want ErrBadInput", o, err)
		}
	}
	api.Queue = nil
	if _, err := api.Send(context.Background(), "pt-alpha", "x", SendOptions{Queue: true}); !errors.Is(err, ErrNoQueue) {
		t.Fatalf("err = %v, want ErrNoQueue", err)
	}
}

// A message whose agent exits, or whose session closes, is reported
// undelivered, never silently dropped and never typed anywhere else.
func TestQueueReportsUndeliverableMessages(t *testing.T) {
	api, c := queueAPI(t, claudeBusyLooking())
	res, _ := api.Send(context.Background(), "pt-alpha", "later", SendOptions{Queue: true})
	cutoff := time.Now().Add(time.Second)

	c.list[0].Panes[0].Exited = true
	agents, _ := api.List(context.Background())
	evs := api.DeliverQueued(context.Background(), agents, cutoff)
	if len(evs) != 1 || len(evs[0].Dropped) != 1 || evs[0].Dropped[0].ID != res.QueueID || evs[0].Agent != "pt-alpha" {
		t.Fatalf("events = %+v, want the message dropped for an exited agent", evs)
	}
	if len(c.pastes) != 0 {
		t.Fatal("typed into an exited agent")
	}
	doc, _ := api.Queued(context.Background(), nil)
	if len(doc.Queues) != 1 || len(doc.Queues[0].History) != 1 || doc.Queues[0].History[0].Outcome != respond.OutcomeUndelivered {
		t.Fatalf("Queued = %+v, want the undelivered record visible", doc)
	}

	// A session that is gone altogether: its queue is listed without an agent.
	c.list[0].Panes[0].Exited = false
	c.snap = claudeBusyLooking()
	if _, err := api.Send(context.Background(), "pt-alpha", "for a session about to close", SendOptions{Queue: true}); err != nil {
		t.Fatal(err)
	}
	c.list = []daemon.SessionInfo{}
	evs = api.DeliverQueued(context.Background(), nil, time.Now().Add(time.Second))
	if len(evs) != 1 || len(evs[0].Dropped) != 1 || evs[0].Agent != "" {
		t.Fatalf("events = %+v, want the message dropped for a gone session", evs)
	}
	doc, _ = api.Queued(context.Background(), nil)
	if len(doc.Queues) != 1 || doc.Queues[0].Agent != nil {
		t.Fatalf("Queued = %+v, want the gone session's queue listed with no agent", doc)
	}
}

// A message queued after the list the watcher acted on was read is never
// written off on the strength of that older list.
func TestQueueDropRespectsTheListTime(t *testing.T) {
	api, c := queueAPI(t, claudeBusyLooking())
	asOf := time.Now().Add(-time.Minute)
	if _, err := api.Send(context.Background(), "pt-alpha", "new", SendOptions{Queue: true}); err != nil {
		t.Fatal(err)
	}
	c.list[0].Panes[0].Exited = true
	agents, _ := api.List(context.Background())
	api.DeliverQueued(context.Background(), agents, asOf)
	c.list[0].Panes[0].Exited = false
	if p := pendingFor(t, api); len(p) != 1 {
		t.Fatalf("pending = %+v, want the newer message kept", p)
	}
}

func TestCancelQueued(t *testing.T) {
	api, _ := queueAPI(t, claudeBusyLooking())
	a, _ := api.Send(context.Background(), "pt-alpha", "one", SendOptions{Queue: true})
	api.Send(context.Background(), "pt-alpha", "two", SendOptions{Queue: true})
	api.Send(context.Background(), "pt-alpha", "three", SendOptions{Queue: true})

	got, err := api.CancelQueued(context.Background(), "pt-alpha", a.QueueID)
	if err != nil || len(got) != 1 || got[0].ID != a.QueueID {
		t.Fatalf("CancelQueued = %+v %v", got, err)
	}
	_, err = api.CancelQueued(context.Background(), "pt-alpha", a.QueueID)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancelling twice: err = %v, want ErrNotFound", err)
	}
	// #109: the agent exists, so the message must not say it does not, and
	// it says what became of the message.
	if msg := err.Error(); strings.Contains(msg, "no such agent") || !strings.Contains(msg, "no longer held") || !strings.Contains(msg, "cancelled") {
		t.Fatalf("cancelling twice says %q", msg)
	}
	_, err = api.CancelQueued(context.Background(), "pt-alpha", "never-queued")
	if !errors.Is(err, ErrNotFound) || strings.Contains(err.Error(), "no such agent") {
		t.Fatalf("cancelling an unknown id: %v", err)
	}
	got, err = api.CancelQueued(context.Background(), "pt-alpha", "all")
	if err != nil || len(got) != 2 {
		t.Fatalf("cancel all = %+v %v", got, err)
	}
	if p := pendingFor(t, api); len(p) != 0 {
		t.Fatalf("pending = %+v", p)
	}
}

// A message is keyed on the agent's process too: the same session id with a
// new process (a daemon restart reuses ids) is a different agent.
func TestQueueKeyIncludesTheProcess(t *testing.T) {
	api, c := queueAPI(t, claudeBusyLooking())
	api.Send(context.Background(), "pt-alpha", "for the first process", SendOptions{Queue: true})
	c.list[0].Panes[0].PID = 11
	c.snap = claudeIdleWith("", pane.Style{})
	agents, _ := api.List(context.Background())
	api.DeliverQueued(context.Background(), agents, time.Now().Add(time.Second))
	if len(c.pastes) != 0 {
		t.Fatalf("delivered to a different process: %q", c.pastes)
	}
}
