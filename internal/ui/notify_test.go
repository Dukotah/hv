package ui

import (
	"context"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/rank"
)

// runNotifyCmd executes a command and any batch it returns, as the program would.
func runNotifyCmd(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	if b, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range b {
			runNotifyCmd(c)
		}
	}
}

func notifyItem(id string, b rank.Bucket) rank.Item {
	return rank.Item{Session: fleet.Session{ID: id, Name: id}, Bucket: b, Why: "why " + id}
}

// TestConsoleNotifiesExceptTheForegroundAgent: the Console's poll notifies on
// a transition into waiting, but not for the agent open in front of the user.
func TestConsoleNotifiesExceptTheForegroundAgent(t *testing.T) {
	t.Setenv(config.NotifyEnv, config.NotifyDesktop)
	mgr := newFakeManager(t, 1, 80, 25)
	m := ownedConsole(t, mgr)
	var (
		mu   sync.Mutex
		sent []string
	)
	m.notifier.send = func(_ context.Context, n notify.Notification) error {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, n.ID)
		return nil
	}

	m.Update(keyPress("enter"))
	if m.mode != modePanes || m.panes.sid != "s1" {
		t.Fatalf("could not open the agent: mode %v", m.mode)
	}
	t0 := time.Unix(1_700_000_000, 0)
	m.items = []rank.Item{notifyItem("s1", rank.BucketWorking), notifyItem("other", rank.BucketWorking)}
	runNotifyCmd(m.notifyScan(t0))
	m.items = []rank.Item{notifyItem("s1", rank.BucketBlocked), notifyItem("other", rank.BucketBlocked)}
	runNotifyCmd(m.notifyScan(t0.Add(2 * time.Second)))

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 || sent[0] != "other" {
		t.Fatalf("sent = %v, want only the agent not in front of the user", sent)
	}
}

// TestATestModelNeverNotifies: a model built without Run is silent, so the
// test suite never puts a toast on the desktop of whoever runs it.
func TestATestModelNeverNotifies(t *testing.T) {
	t.Setenv(config.NotifyEnv, config.NotifyBoth)
	m := newModel(Options{})
	t0 := time.Unix(1_700_000_000, 0)
	m.items = []rank.Item{notifyItem("a", rank.BucketWorking)}
	_ = m.notifyScan(t0)
	m.items = []rank.Item{notifyItem("a", rank.BucketBlocked)}
	if cmd := m.notifyScan(t0.Add(time.Second)); cmd != nil {
		t.Fatal("a model not started by Run produced a notification")
	}
}

func TestNotifyFlip(t *testing.T) {
	for _, tc := range []struct {
		from    string
		desktop bool
		want    string
	}{
		{"", true, config.NotifyOff},      // default desktop -> off
		{"", false, config.NotifyBoth},    // default desktop + bell
		{"bell", true, config.NotifyBoth}, // add desktop
		{"both", false, config.NotifyDesktop},
		{"off", false, config.NotifyBell},
		{"junk", true, config.NotifyOff}, // junk reads as the default
	} {
		c := config.Config{Notify: tc.from}
		notifyFlip(&c, tc.desktop)
		if c.Notify != tc.want {
			t.Errorf("flip(%q, desktop=%v) = %q, want %q", tc.from, tc.desktop, c.Notify, tc.want)
		}
	}
}
