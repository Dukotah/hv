package roster

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/session"
)

// TestFromDaemonMatchesFromSessions: `hv restore` reads the roster the
// daemon client sees, so the client-side conversion must make the same
// choices as the in-process one: skip exited panes and command-less ones,
// name by ID when unnamed, and take the pane's directory, falling back to
// the session's when the pane does not know it.
func TestFromDaemonMatchesFromSessions(t *testing.T) {
	got := FromDaemon([]daemon.SessionInfo{
		{ID: "s1", Name: "live", CWD: "/session", Panes: []daemon.PaneInfo{{ID: "p1", Command: []string{"claude"}, CWD: "/pane"}}},
		{ID: "s2", Name: "dead", Panes: []daemon.PaneInfo{{ID: "p1", Command: []string{"claude"}, CWD: "/b", Exited: true}}},
		{ID: "s3", CWD: "/fallback", Panes: []daemon.PaneInfo{
			{ID: "p1", CWD: "/no-command"},
			{ID: "p2", Command: []string{"codex", "--x"}},
		}},
		{ID: "s4", Name: "empty"},
	})
	want := []Entry{
		{Name: "live", Dir: "/pane", Command: []string{"claude"}},
		{Name: "s3", Dir: "/fallback", Command: []string{"codex", "--x"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FromDaemon = %v, want %v", got, want)
	}
}

// TestFromDaemonCopiesTheCommand: an Entry must not alias the caller's
// slice, or a later edit of the session list would rewrite the roster.
func TestFromDaemonCopiesTheCommand(t *testing.T) {
	cmd := []string{"claude"}
	got := FromDaemon([]daemon.SessionInfo{{ID: "s", Panes: []daemon.PaneInfo{{Command: cmd}}}})
	cmd[0] = "changed"
	if got[0].Command[0] != "claude" {
		t.Fatalf("Entry.Command aliases the session's slice: %v", got[0].Command)
	}
}

type fakeLister struct {
	mu   sync.Mutex
	list []session.Info
	err  error
	n    int
}

func (f *fakeLister) set(list []session.Info, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list, f.err = list, err
}

func (f *fakeLister) List(context.Context) ([]session.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return f.list, f.err
}

func (f *fakeLister) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// TestWatchKeepsTheRosterInStepAndSurvivesAFailedList is the contract the
// daemon relies on for `hv restore`: the live roster follows the manager, a
// List error leaves the last good roster in place rather than emptying it
// (an empty roster would mean "nothing to bring back"), and Watch returns
// when its context ends.
func TestWatchKeepsTheRosterInStepAndSurvivesAFailedList(t *testing.T) {
	t.Setenv(DirEnv, t.TempDir())
	m := &fakeLister{}
	m.set([]session.Info{{ID: "s1", Name: "api", Panes: []session.PaneInfo{{Command: []string{"claude"}, Dir: "/src/api"}}}}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Watch(ctx, m, 10*time.Millisecond, func(err error) { t.Errorf("onErr: %v", err) })
		close(done)
	}()

	want := []Entry{{Name: "api", Dir: "/src/api", Command: []string{"claude"}}}
	waitRoster(t, want)

	// A failing List must not erase what was saved.
	m.set(nil, errors.New("daemon busy"))
	before := m.calls()
	for m.calls() < before+3 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := read("roster"); !reflect.DeepEqual(got, want) {
		t.Fatalf("after failing Lists the roster is %v, want it kept as %v", got, want)
	}

	// The agent exits: the roster empties.
	m.set(nil, nil)
	waitRoster(t, nil)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not return after its context ended")
	}
}

// waitRoster waits for the saved live roster to equal want (nil and empty
// are the same list).
func waitRoster(t *testing.T, want []Entry) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := read("roster")
		if (len(got) == 0 && len(want) == 0) || reflect.DeepEqual(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("roster = %v, want %v", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
