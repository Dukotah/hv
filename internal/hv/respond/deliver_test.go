package respond

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/pane"
)

func delivererOn(t *testing.T, lines []string) (*Deliverer, *Queue, *pane.Fake) {
	t.Helper()
	f, pf := fakePane()
	q := testQueue(t)
	return &Deliverer{Queue: q, Peeker: peekerOn(t, lines), Pane: pf}, q, f
}

func TestDeliverWaitsForRest(t *testing.T) {
	cases := []struct {
		name, screen, wantReason string
	}{
		{"a working agent is not interrupted", "working", "working"},
		{"a blocked agent is not typed into", "permission", "needs_input"},
		{"a draft in the box is not pasted over", "idle-typed", "unsent text"},
		{"a rate-limited agent is not typed into", "limit", "limit_reached"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, q, f := delivererOn(t, screen(t, tc.screen))
			q.Add(QueueKey(claudeSession()), "run the tests again", "")

			got, err := d.Deliver(context.Background(), claudeSession())
			if err != nil {
				t.Fatalf("Deliver: %v", err)
			}
			if got.Delivered {
				t.Fatal("delivered to an agent that is not at rest")
			}
			if len(f.Pastes) != 0 || len(f.Keys) != 0 {
				t.Fatalf("typed anyway: pastes %q keys %v", f.Pastes, f.Keys)
			}
			if !strings.Contains(got.Reason, tc.wantReason) {
				t.Errorf("Reason = %q, want it to mention %q", got.Reason, tc.wantReason)
			}
			// The message is still queued, and was never claimed: nothing may
			// be claimed that cannot be sent.
			f2, _ := q.Read(QueueKey(claudeSession()))
			if len(f2.Pending) != 1 || f2.Claimed != nil {
				t.Fatalf("queue = %+v, want the message still pending and unclaimed", f2)
			}
		})
	}
}

func TestDeliverAtRestTypesOnceAndSettles(t *testing.T) {
	d, q, f := delivererOn(t, screen(t, "idle"))
	key := QueueKey(claudeSession())
	item, _ := q.Add(key, "now push the branch", "")

	got, err := d.Deliver(context.Background(), claudeSession())
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if !got.Delivered || got.Item.ID != item.ID {
		t.Fatalf("Delivery = %+v, want the queued message delivered", got)
	}
	if !got.Rest.AtRest || !strings.Contains(got.Rest.Reason, "empty input box") {
		t.Errorf("Rest = %+v, want it to explain why the agent was ready", got.Rest)
	}
	if len(f.Pastes) != 1 || string(f.Pastes[0]) != "now push the branch" {
		t.Fatalf("Pastes = %q, want exactly one paste of the text", f.Pastes)
	}
	if got := keyNames(f); len(got) != 1 || got[0] != "enter" {
		t.Fatalf("keys = %v, want exactly one submit", got)
	}
	file, _ := q.Read(key)
	if len(file.Pending) != 0 || file.Claimed != nil {
		t.Fatalf("queue = %+v, want it empty and settled", file)
	}
	if rec, ok := file.Outcome(item.ID); !ok || rec.Outcome != OutcomeDelivered {
		t.Fatalf("Outcome = %+v, %v; want delivered", rec, ok)
	}
}

func TestDeliverSendsOneMessagePerCall(t *testing.T) {
	// Delivering puts the agent back to work, so the second message waits for
	// the next rest rather than being pasted into a live turn.
	d, q, f := delivererOn(t, screen(t, "idle"))
	key := QueueKey(claudeSession())
	q.Add(key, "first", "")
	q.Add(key, "second", "")

	got, err := d.Deliver(context.Background(), claudeSession())
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if !got.Delivered || got.Item.Text != "first" {
		t.Fatalf("Delivery = %+v, want the oldest message", got)
	}
	if got.Pending != 1 {
		t.Errorf("Pending = %d, want the second message still queued", got.Pending)
	}
	if len(f.Pastes) != 1 {
		t.Fatalf("Pastes = %q, want one", f.Pastes)
	}
}

func TestDeliverWithNothingQueuedNeverReadsThePane(t *testing.T) {
	d, _, f := delivererOn(t, screen(t, "idle"))
	got, err := d.Deliver(context.Background(), claudeSession())
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got.Delivered || !strings.Contains(got.Reason, "nothing queued") {
		t.Fatalf("Delivery = %+v, want a nothing-queued no-op", got)
	}
	if len(f.Pastes) != 0 || len(f.Keys) != 0 {
		t.Fatal("typed with nothing queued")
	}
}

func TestDeliverNeverDeliversToASessionWithNoPane(t *testing.T) {
	// Deliverable 4 again: no screen means hv cannot know the agent is at
	// rest, so a queued message waits for ever rather than being sent blind.
	q := testQueue(t)
	q.Add(QueueKey(claudeSession()), "hello?", "")
	d := &Deliverer{Queue: q, Peeker: &Peeker{Registry: registry(t)}}

	got, err := d.Deliver(context.Background(), claudeSession())
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got.Delivered {
		t.Fatal("delivered to a session hv owns no pane for")
	}
	if !strings.Contains(got.Reason, "owns no pane") {
		t.Errorf("Reason = %q, want the no-pane explanation", got.Reason)
	}
	if pending, _ := q.Pending(QueueKey(claudeSession())); len(pending) != 1 {
		t.Error("the message was not kept for when a pane exists")
	}
}

func TestDeliverRefusesWhenThereIsNoInputPath(t *testing.T) {
	q := testQueue(t)
	q.Add(QueueKey(claudeSession()), "hello?", "")
	d := &Deliverer{Queue: q, Peeker: peekerOn(t, screen(t, "idle"))}
	if _, err := d.Deliver(context.Background(), claudeSession()); !errors.Is(err, ErrNoPane) {
		t.Fatalf("err = %v, want ErrNoPane", err)
	}
	if pending, _ := q.Pending(QueueKey(claudeSession())); len(pending) != 1 {
		t.Error("the message was consumed although it was never sent")
	}
}

func TestDeliverFailureIsNeverRetried(t *testing.T) {
	// A paste that errors does not prove the agent received nothing, so the
	// message is settled as failed rather than requeued.
	f := pane.NewFake(100, 30)
	boom := errors.New("pty is gone")
	q := testQueue(t)
	key := QueueKey(claudeSession())
	item, _ := q.Add(key, "doomed", "")
	d := &Deliverer{
		Queue:  q,
		Peeker: peekerOn(t, screen(t, "idle")),
		Pane:   func(fleet.Session) (Typist, bool) { return failingTypist{Fake: f, err: boom}, true },
	}

	if _, err := d.Deliver(context.Background(), claudeSession()); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the paste failure", err)
	}
	file, _ := q.Read(key)
	if len(file.Pending) != 0 {
		t.Fatalf("Pending = %+v; a failed delivery must not be requeued", file.Pending)
	}
	if rec, _ := file.Outcome(item.ID); rec.Outcome != OutcomeFailed {
		t.Fatalf("Outcome = %q, want %q", rec.Outcome, OutcomeFailed)
	}
	// A second pass sends nothing at all.
	got, err := d.Deliver(context.Background(), claudeSession())
	if err != nil {
		t.Fatalf("second Deliver: %v", err)
	}
	if got.Delivered {
		t.Fatal("a failed message was delivered on the retry pass")
	}
}

func TestDeliverRecoversACrashedClaimWithoutResendingIt(t *testing.T) {
	// The whole at-most-once story, end to end: the message was claimed, hv
	// died, and the next Deliver writes it off instead of typing it.
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	key := QueueKey(claudeSession())
	dying := &Queue{Dir: dir, Now: func() time.Time { return now }}
	item, _ := dying.Add(key, "the lost message", "")
	if _, ok, err := dying.Claim(key); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}

	f, pf := fakePane()
	fresh := &Queue{Dir: dir, Now: func() time.Time { return now.Add(time.Hour) }}
	d := &Deliverer{Queue: fresh, Peeker: peekerOn(t, screen(t, "idle")), Pane: pf}

	got, err := d.Deliver(context.Background(), claudeSession())
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if got.Abandoned == nil || got.Abandoned.ID != item.ID {
		t.Fatalf("Abandoned = %+v, want the crashed claim reported", got.Abandoned)
	}
	if got.Delivered {
		t.Fatal("the abandoned message was delivered after all")
	}
	if len(f.Pastes) != 0 || len(f.Keys) != 0 {
		t.Fatalf("typed an abandoned message: pastes %q keys %v", f.Pastes, f.Keys)
	}
	file, _ := fresh.Read(key)
	if rec, _ := file.Outcome(item.ID); rec.Outcome != OutcomeAbandoned {
		t.Fatalf("Outcome = %q, want %q", rec.Outcome, OutcomeAbandoned)
	}
}

func TestDeliverConcurrentPassesDeliverOnce(t *testing.T) {
	// Two refresh loops racing on one session: exactly one paste reaches the
	// agent, because the claim is the gate.
	d, q, f := delivererOn(t, screen(t, "idle"))
	q.Add(QueueKey(claudeSession()), "exactly once", "")

	const n = 6
	done := make(chan Delivery, n)
	for i := 0; i < n; i++ {
		go func() {
			got, err := d.Deliver(context.Background(), claudeSession())
			if err != nil {
				t.Errorf("Deliver: %v", err)
			}
			done <- got
		}()
	}
	delivered := 0
	for i := 0; i < n; i++ {
		if (<-done).Delivered {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("%d passes delivered the message, want exactly 1", delivered)
	}
	if len(f.Pastes) != 1 {
		t.Fatalf("Pastes = %q, want exactly one", f.Pastes)
	}
}

func TestRestOnAnUnidentifiedPaneIsNotRest(t *testing.T) {
	p := peekerOn(t, screen(t, "idle"))
	sess := claudeSession()
	sess.Harness = ""
	rest, err := p.Rest(context.Background(), sess)
	if err != nil {
		t.Fatal(err)
	}
	if rest.AtRest || !strings.Contains(rest.Reason, "no harness manifest") {
		t.Fatalf("Rest = %+v, want a refusal that names the reason", rest)
	}
}

func TestQueueKeyPrefersTheConversationUUID(t *testing.T) {
	sess := claudeSession()
	if got := QueueKey(sess); got != sess.SessionID {
		t.Errorf("QueueKey = %q, want the conversation uuid", got)
	}
	sess.SessionID = ""
	if got := QueueKey(sess); got != sess.ID {
		t.Errorf("QueueKey = %q, want the fleet id as the fallback", got)
	}
}
