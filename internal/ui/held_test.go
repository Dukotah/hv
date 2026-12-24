package ui

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/remote"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/testsock"
)

// TestWaitingTimesSurviveAConsoleReattach is issue #32: the time an agent has
// spent waiting is held by the daemon, so a Console that is closed and opened
// again still says how long each agent has waited, and "waited longest" order
// (what `w` jumps to) is the same in the second Console as in the first.
//
// A real daemon.Server with a real session.Mux and two real panes; each
// "Console" is a fresh daemon connection, a fresh remote.Manager and a fresh
// Tracker — everything a Console has of its own — running the Console's scan.
// The daemon's watcher (the notifier in cmd/hv, which reads agents through
// agentapi) is stood in for by its one call into the daemon, RecordPaneStates,
// so the test needs no harness manifest and no agent.
func TestWaitingTimesSurviveAConsoleReattach(t *testing.T) {
	checkWaitingTimesAcrossConsoles(t, false)
}

// A split shares its session ID with the first pane, but has its own clock.
func TestSplitWaitingTimesSurviveAConsoleReattach(t *testing.T) {
	checkWaitingTimesAcrossConsoles(t, true)
}

func checkWaitingTimesAcrossConsoles(t *testing.T, split bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("this test runs a POSIX shell in a PTY")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skipf("no /bin/sh: %v", err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := session.New()
	t.Cleanup(func() { _ = mux.Close() })
	ep := daemon.Endpoint{Addr: testsock.Path(t, "hv.sock")}
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport: daemon.DefaultTransport(), Endpoint: ep, Logger: quiet,
		Version: "held-test", HandshakeTimeout: 5 * time.Second, Manager: mux,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen: %v", err)
	}
	sctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(sctx) }()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
		stop()
		<-done
	})

	// console opens a Console's own connection and Manager.
	console := func(name string) *remote.Manager {
		t.Helper()
		dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cli, err := daemon.Dial(dctx, daemon.ClientOptions{Endpoint: ep, Name: name})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		m := remote.New(cli, remote.Options{Name: name, Logger: quiet})
		t.Cleanup(func() { _ = m.Close(); _ = cli.Close() })
		return m
	}

	ctx := context.Background()
	first := console("console-1")
	type agent struct {
		sid  session.ID
		pane session.PaneID
		pid  int
	}
	start := func(name string) agent {
		info, err := first.Create(ctx, session.CreateSpec{
			Name: name, Cols: 40, Rows: 5,
			First: &session.PaneSpec{Command: []string{"/bin/sh", "-c", "sleep 60"}},
		})
		if err != nil || len(info.Panes) != 1 || info.Panes[0].Pid <= 0 {
			t.Fatalf("Create %s: %+v, %v", name, info, err)
		}
		return agent{info.ID, info.Panes[0].ID, info.Panes[0].Pid}
	}
	early := start("early")
	var late agent
	if split {
		p, err := first.NewPane(ctx, early.sid, session.PaneSpec{
			Command: []string{"/bin/sh", "-c", "sleep 60"},
			Target:  early.pane,
			Split:   layout.Columns,
		})
		if err != nil || p.Pid <= 0 {
			t.Fatalf("NewPane: %+v, %v", p, err)
		}
		late = agent{early.sid, p.ID, p.Pid}
	} else {
		late = start("late")
	}

	// The daemon's watcher reads both agents once a minute for ten minutes:
	// "early" has been waiting the whole time, "late" started waiting three
	// minutes ago. The last reading is now, so it is fresh.
	now := time.Now()
	for m := 10; m >= 0; m-- {
		lateState := fleet.StateWorking
		if m <= 3 {
			lateState = fleet.StateNeedsInput
		}
		srv.RecordPaneStates([]daemon.PaneStateReading{
			{SessionID: string(early.sid), PaneID: string(early.pane), State: fleet.StateNeedsInput},
			{SessionID: string(late.sid), PaneID: string(late.pane), State: lateState},
		}, now.Add(-time.Duration(m)*time.Minute))
	}

	// What the Console's sources find: both agents, from the process table,
	// waiting. Listed "late" first, so only the clocks can order them.
	src := &stateSource{sessions: []fleet.Session{
		{ID: fmt.Sprintf("pid:%d", late.pid), PID: late.pid, State: fleet.StateNeedsInput, StateReason: "r"},
		{ID: fmt.Sprintf("pid:%d", early.pid), PID: early.pid, State: fleet.StateNeedsInput, StateReason: "r"},
	}}

	check := func(label string, items []rank.Item, scanAt time.Time) {
		t.Helper()
		if len(items) != 2 {
			t.Fatalf("%s: %d items, want 2", label, len(items))
		}
		if items[0].Session.PID != early.pid || items[1].Session.PID != late.pid {
			t.Fatalf("%s: order is pid %d then %d; want the agent that has waited longest (%d) first",
				label, items[0].Session.PID, items[1].Session.PID, early.pid)
		}
		if got, want := items[0].Session.LastChange, now.Add(-10*time.Minute); !got.Equal(want) {
			t.Fatalf("%s: early has waited since %v (%s), want %v (10m)", label, got, scanAt.Sub(got), want)
		}
		if got, want := items[1].Session.LastChange, now.Add(-3*time.Minute); !got.Equal(want) {
			t.Fatalf("%s: late has waited since %v (%s), want %v (3m)", label, got, scanAt.Sub(got), want)
		}
	}

	// The first Console.
	tr := rank.NewTracker()
	at := time.Now()
	check("first Console", scanWith(ctx, []fleet.Source{src}, at, nil, tr, first).Items, at)
	_ = first.Close()

	// Closed and opened again: a new connection, a new Tracker that has never
	// seen either agent. Before #32 it started both clocks at zero.
	second := console("console-2")
	at = time.Now()
	check("reopened Console", scanWith(ctx, []fleet.Source{src}, at, nil, rank.NewTracker(), second).Items, at)
}

// TestHeldStatesDegradeToTodaysBehaviour: no Manager, or a Manager that holds
// nothing (an in-process one, an older daemon), dates a session from when the
// Console first sees it, exactly as before.
func TestHeldStatesDegradeToTodaysBehaviour(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	src := &stateSource{sessions: []fleet.Session{
		{ID: "pid:42", PID: 42, State: fleet.StateNeedsInput, StateReason: "r"},
	}}
	for _, mgr := range []session.Manager{nil, &heldFakeManager{}} {
		items := scanWith(context.Background(), []fleet.Source{src}, t0, nil, rank.NewTracker(), mgr).Items
		if got := items[0].Session.LastChange; !got.Equal(t0) {
			t.Fatalf("mgr %T: LastChange = %v, want first sight (%v)", mgr, got, t0)
		}
	}
}

// heldFakeManager lists one pane for pid 42 with no held state, as an older
// daemon's would be.
type heldFakeManager struct{ session.Manager }

func (heldFakeManager) List(context.Context) ([]session.Info, error) {
	return []session.Info{{ID: "s", Panes: []session.PaneInfo{{ID: "p", Pid: 42}}}}, nil
}
