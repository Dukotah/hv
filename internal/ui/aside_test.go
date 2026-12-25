package ui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/aside"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/rank"
)

// asideScan is one poll's result for sessions, ranked as scanWith ranks.
func asideScan(at time.Time, sessions ...fleet.Session) scanMsg {
	items := rank.Inbox(sessions, at)
	return scanMsg(scanResult{At: at, Items: items, Count: rank.Counts(items)})
}

func waitingSess(id string, since time.Time) fleet.Session {
	return fleet.Session{ID: id, Name: id, State: fleet.StateNeedsInput, LastChange: since}
}

// TestAckKeyMovesTheRowAsideUntilItsStateChanges walks the issue's three
// checks through the model: ack survives a rescan in the same state, is
// dropped on a state change, and the badge counts only the rest.
func TestAckKeyMovesTheRowAsideUntilItsStateChanges(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 120, 30
	t0 := time.Now()
	w, other := waitingSess("w", t0.Add(-time.Hour)), waitingSess("o", t0.Add(-time.Minute))
	m.Update(asideScan(t0, w, other))
	m.focusID = "w"

	m.Update(tea.KeyPressMsg(tea.Key{Code: 'm', Text: "m"}))
	if m.counts[rank.BucketBlocked] != 1 || m.counts[rank.BucketAside] != 1 {
		t.Fatalf("after m: counts = %v, want 1 waiting, 1 set aside", m.counts)
	}
	if m.focusID != "w" {
		t.Fatalf("focus moved off the row that was set aside: %q", m.focusID)
	}
	if !strings.Contains(m.status, "set aside") {
		t.Fatalf("status = %q", m.status)
	}
	out := ansi.Strip(m.render())
	if !strings.Contains(out, "1 WAITING") || !strings.Contains(out, "SET ASIDE (1)") || !strings.Contains(out, "seen · ") {
		t.Fatalf("the set-aside row is not drawn as such, or the badge counts it:\n%s", out)
	}

	// Same state on the next poll: still aside.
	m.Update(asideScan(t0.Add(2*time.Second), w, other))
	if m.counts[rank.BucketAside] != 1 {
		t.Fatalf("the ack did not survive a rescan in the same state: %v", m.counts)
	}

	// A state change ends it, and the mark is gone for good.
	working := w
	working.State, working.LastChange = fleet.StateWorking, t0.Add(3*time.Second)
	m.Update(asideScan(t0.Add(4*time.Second), working, other))
	if m.counts[rank.BucketAside] != 0 || len(m.asides) != 0 {
		t.Fatalf("a state change did not end the ack: counts %v marks %v", m.counts, m.asides)
	}
	m.Update(asideScan(t0.Add(6*time.Second), w, other))
	if m.counts[rank.BucketBlocked] != 2 {
		t.Fatalf("the old ack came back with the old state: %v", m.counts)
	}
}

// TestSnoozeKeyAndPuttingBack: z snoozes, the same key on the set-aside row
// puts it back.
func TestSnoozeKeyAndPuttingBack(t *testing.T) {
	m := newModel(Options{})
	t0 := time.Now()
	w := waitingSess("w", t0.Add(-time.Minute))
	m.Update(asideScan(t0, w))
	m.focusID = "w"

	m.Update(tea.KeyPressMsg(tea.Key{Code: 'z', Text: "z"}))
	a, ok := m.asides["w"]
	if !ok || a.Kind != rank.AsideSnooze || a.Until.Sub(a.At) != snoozeShort {
		t.Fatalf("z did not snooze for %v: %+v", snoozeShort, a)
	}
	if m.counts[rank.BucketBlocked] != 0 || !strings.Contains(m.status, "snoozed w until") {
		t.Fatalf("after z: counts %v status %q", m.counts, m.status)
	}

	_, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: 'z', Text: "z"}))
	if len(m.asides) != 0 || cmd == nil || !strings.Contains(m.status, "back") {
		t.Fatalf("z on a snoozed row did not put it back: marks %v cmd %v status %q", m.asides, cmd != nil, m.status)
	}
	m.Update(asideScan(t0.Add(2*time.Second), w))
	if m.counts[rank.BucketBlocked] != 1 {
		t.Fatalf("the row did not come back: %v", m.counts)
	}
}

// TestAsideStatusClearsWhenTheMarkChangesElsewhere is from the v0.4.0
// playtest: after z put an agent back, `hv ack` in another terminal set it
// aside again, and the footer still said "w is back in the list".
func TestAsideStatusClearsWhenTheMarkChangesElsewhere(t *testing.T) {
	m := newModel(Options{})
	m.asidePath = filepath.Join(t.TempDir(), "aside.json")
	t0 := time.Now()
	w := waitingSess("w", t0.Add(-time.Minute))
	m.Update(asideScan(t0, w))
	m.focusID = "w"
	m.Update(tea.KeyPressMsg(tea.Key{Code: 'z', Text: "z"}))
	m.Update(tea.KeyPressMsg(tea.Key{Code: 'z', Text: "z"}))
	m.Update(asideScan(t0.Add(time.Second), w))
	if !strings.Contains(m.status, "back in the list") {
		t.Fatalf("a poll with nothing changed took the line down: %q", m.status)
	}

	// `hv ack w` from the CLI writes the shared file.
	a, err := rank.NewAside(w, rank.AsideAck, 0, t0.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := aside.Save(m.asidePath, aside.Marks{a.ID: a}, t0.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	m.Update(asideScan(t0.Add(3*time.Second), w))
	if m.counts[rank.BucketAside] != 1 {
		t.Fatalf("the CLI's ack did not reach the Console: %v", m.counts)
	}
	if strings.Contains(m.status, "back in the list") {
		t.Fatalf("the footer still says %q after the agent was set aside elsewhere", m.status)
	}
}

// TestSetAsideIsNotWaitingForNotifications: no notification while an agent
// is set aside.
func TestSetAsideIsNotWaitingForNotifications(t *testing.T) {
	if got := bucketStatus(rank.BucketAside); got != notify.StatusOther {
		t.Fatalf("bucketStatus(set aside) = %v, want StatusOther", got)
	}
}

func TestAsideKeys(t *testing.T) {
	for key, want := range map[string]action{"m": actAck, "z": actSnooze, "Z": actSnoozeLong, "shift+z": actSnoozeLong} {
		if got := mapKey(key, key, modeList).Action; got != want {
			t.Errorf("mapKey(%q) = %q, want %q", key, got, want)
		}
		if got := mapKey(key, key, modeFilter).Action; got != actTextRune {
			t.Errorf("%q typed into the filter = %q, want text", key, got)
		}
	}
}
