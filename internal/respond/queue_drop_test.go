package respond

import (
	"path/filepath"
	"testing"
	"time"
)

func TestDropReportsHeldMessagesAsUndelivered(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	q := &Queue{Dir: t.TempDir(), Now: func() time.Time { return now }}
	old, _ := q.Add(sessA, "first", "")
	now = now.Add(time.Minute)
	cutoff := now
	late, _ := q.Add(sessA, "queued after the cutoff", "")

	got, err := q.Drop(sessA, cutoff, "the agent exited")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != old.ID {
		t.Fatalf("Drop = %+v, want only the message queued before the cutoff", got)
	}
	f, _ := q.Read(sessA)
	if len(f.Pending) != 1 || f.Pending[0].ID != late.ID {
		t.Fatalf("Pending = %+v, want the later message kept", f.Pending)
	}
	rec, ok := f.Outcome(old.ID)
	if !ok || rec.Outcome != OutcomeUndelivered || rec.Detail != "the agent exited" {
		t.Fatalf("Outcome = %+v %v, want undelivered with the reason", rec, ok)
	}
	if again, _ := q.Drop(sessA, cutoff, "x"); len(again) != 0 {
		t.Fatalf("a second Drop found %+v", again)
	}
}

func TestQueueDirIsPerInstance(t *testing.T) {
	t.Setenv(QueueDirEnv, "")
	t.Setenv(instanceEnv, "")
	real := DefaultQueueDir()
	t.Setenv(instanceEnv, "send-test")
	test := DefaultQueueDir()
	if real == test || filepath.Base(test) != "queue-send-test" {
		t.Fatalf("real %q, instance %q: want a separate queue-send-test directory", real, test)
	}
}
