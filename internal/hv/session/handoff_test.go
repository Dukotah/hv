package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/layout"
	"github.com/Dukotah/hv/internal/hv/pane"
)

// gridText renders an encoded snapshot's visible grid as text, so a test can
// assert on what the user would actually be looking at.
func gridText(t *testing.T, encoded []byte) string {
	t.Helper()
	snap, err := pane.DecodeSnapshot(encoded)
	if err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	var b strings.Builder
	for _, row := range snap.Grid {
		for _, c := range row.Cells(snap.Cols) {
			if c.Content == "" {
				b.WriteByte(' ')
				continue
			}
			b.WriteString(c.Content)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// TestAHandoffFromANewerBuildIsRefusedRatherThanPartlyApplied is the version
// gate.
//
// Refusing is correct even though the cost is every agent in the handoff.
// Adopting a format we do not understand means wiring panes from fields whose
// meaning has changed under us — and the descriptors in a handoff are the
// channel a client's keystrokes travel down, so the failure mode of a wrong
// guess is typing into the wrong agent. A clean start loses work; a
// mis-adoption can destroy someone else's.
func TestAHandoffFromANewerBuildIsRefusedRatherThanPartlyApplied(t *testing.T) {
	t.Parallel()
	set := layout.NewSet("main", layout.DefaultConstraints)
	doc, err := set.Encode()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(&Handoff{
		Version: HandoffVersion + 1,
		PID:     1234,
		Sessions: []HandoffSession{{
			ID: "s1", Name: "work", BaseCols: 80, BaseRows: 24, Layout: doc,
			Panes: []HandoffPane{{ID: "s1.p1", Command: []string{"claude"}, MasterFD: 9, PID: 99}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := DecodeHandoff(raw); !errors.Is(err, ErrHandoffVersion) {
		t.Fatalf("DecodeHandoff of a newer handoff = %v, want ErrHandoffVersion", err)
	}

	// And the Mux refuses it too, so a caller that built a Handoff struct by
	// hand cannot route around the decoder.
	m := New()
	defer func() { _ = m.Close() }()
	rep, err := m.Adopt(&Handoff{Version: HandoffVersion + 1})
	if !errors.Is(err, ErrHandoffVersion) {
		t.Fatalf("Adopt of a newer handoff = %v, want ErrHandoffVersion", err)
	}
	if rep.Adopted {
		t.Error("report claims the handoff was adopted after refusing it")
	}
	if n, _ := m.List(context.Background()); len(n) != 0 {
		t.Fatalf("refusing a handoff left %d session(s) behind; a half-adopted Mux is the thing the version gate exists to prevent", len(n))
	}
}

// TestAHandoffMissingItsLayoutIsRefused: a pane table without a tree is the
// second-source-of-truth bug mux.go is built to make impossible, so a handoff
// that would create one must not decode at all.
func TestAHandoffMissingItsLayoutIsRefused(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(&Handoff{
		Version:  HandoffVersion,
		Sessions: []HandoffSession{{ID: "s1", Name: "work"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeHandoff(raw); err == nil || !strings.Contains(err.Error(), "no layout") {
		t.Fatalf("DecodeHandoff without a layout = %v, want a refusal naming the layout", err)
	}
}

// TestEncodeHandoffStampsTheVersion: a caller that forgot to set Version must
// not be able to write an unversioned handoff, because the reader's first act
// is a version comparison and 0 would read as "unsupported" forever.
func TestEncodeHandoffStampsTheVersion(t *testing.T) {
	t.Parallel()
	b, err := EncodeHandoff(&Handoff{PID: 7})
	if err != nil {
		t.Fatal(err)
	}
	var got Handoff
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != HandoffVersion {
		t.Fatalf("Version = %d, want %d", got.Version, HandoffVersion)
	}
}

// TestADeadPaneIsCarriedWithItsGridAndStatus.
//
// A pane whose program exited is still part of the layout and its last frame is
// usually the error message explaining why. Dropping it across an upgrade would
// silently answer the user's "what happened?" with an empty window, so it is
// carried — with no process, no descriptor, and an exit status it does not
// invent.
func TestADeadPaneIsCarriedWithItsGridAndStatus(t *testing.T) {
	t.Parallel()
	set := layout.NewSet("main", layout.DefaultConstraints)
	if err := set.Active().Tree.Add("s1.p1", layout.Columns); err != nil {
		t.Fatal(err)
	}
	doc, err := set.Encode()
	if err != nil {
		t.Fatal(err)
	}
	vt := pane.NewVT(40, 5, 0)
	if _, err := vt.Write([]byte("it crashed here")); err != nil {
		t.Fatal(err)
	}
	snap, err := vt.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := pane.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	_ = vt.Close()

	m := New()
	defer func() { _ = m.Close() }()
	rep, err := m.Adopt(&Handoff{
		Version: HandoffVersion, PID: 1,
		Sessions: []HandoffSession{{
			ID: "s1", Name: "work", BaseCols: 40, BaseRows: 5, Layout: doc, NextPane: 1,
			Panes: []HandoffPane{{
				ID: "s1.p1", Command: []string{"claude"}, Cols: 40, Rows: 5,
				PID: 4242, Exited: true, ExitErr: "exit status 2", ExitCode: 2, Snapshot: encoded,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if rep.Panes != 0 || rep.Dead != 1 || rep.Sessions != 1 {
		t.Fatalf("report = %+v, want 1 session, 0 live panes, 1 dead pane", rep)
	}

	ctx := context.Background()
	info, err := m.Get(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Panes) != 1 {
		t.Fatalf("panes = %d, want 1", len(info.Panes))
	}
	p := info.Panes[0]
	if !p.Exited || p.ExitCode != 2 || p.Pid != 4242 {
		t.Fatalf("pane = %+v, want exited with code 2 and pid 4242", p)
	}
	got, err := m.Snapshot(ctx, "s1", "s1.p1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gridText(t, got), "it crashed here") {
		t.Fatalf("the dead pane's last frame was lost; grid was:\n%s", gridText(t, got))
	}

	// And it must be closable: a dead pane whose publisher never ran would
	// otherwise block ClosePane forever on a channel nothing closes.
	done := make(chan error, 1)
	go func() { done <- m.ClosePane(ctx, "s1", "s1.p1") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ClosePane on an adopted dead pane: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ClosePane on an adopted dead pane hung")
	}
}

// TestAdoptingASessionWhoseLayoutIsRefusedDropsThatSessionOnly.
//
// One unreadable session must not cost the others. The alternative — refusing
// the whole handoff on the first bad session — means one corrupt tree kills
// every agent in the daemon.
func TestAdoptingASessionWhoseLayoutIsRefusedDropsThatSessionOnly(t *testing.T) {
	t.Parallel()
	set := layout.NewSet("main", layout.DefaultConstraints)
	if err := set.Active().Tree.Add("s2.p1", layout.Columns); err != nil {
		t.Fatal(err)
	}
	good, err := set.Encode()
	if err != nil {
		t.Fatal(err)
	}
	m := New()
	defer func() { _ = m.Close() }()
	rep, err := m.Adopt(&Handoff{
		Version: HandoffVersion, PID: 1,
		Sessions: []HandoffSession{
			{ID: "s1", Name: "broken", BaseCols: 80, BaseRows: 24,
				// A split with one child: layout.FromDoc rejects it.
				Layout: json.RawMessage(`{"v":1,"active":0,"workspaces":[{"name":"main","root":{"id":"@1","orient":1,"ratio":0.5,"a":{"id":"x"}}}]}`),
				Panes:  []HandoffPane{{ID: "x", Exited: true}}},
			{ID: "s2", Name: "fine", BaseCols: 80, BaseRows: 24, Layout: good,
				Panes: []HandoffPane{{ID: "s2.p1", Cols: 80, Rows: 24, Exited: true, ExitCode: 0}}},
		},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if rep.Sessions != 1 {
		t.Fatalf("sessions adopted = %d, want 1 (the good one)", rep.Sessions)
	}
	if len(rep.Problems) != 1 || !strings.Contains(rep.Problems[0], "s1") {
		t.Fatalf("problems = %v, want one naming s1; a session that was lost must be reported, not hidden", rep.Problems)
	}
	if _, err := m.Get(context.Background(), "s2"); err != nil {
		t.Fatalf("the good session did not survive a bad one: %v", err)
	}
}

// TestAdoptRefusesToOverwriteAManagerThatAlreadyOwnsSessions: adopting on top
// of live sessions would reuse pane ids and leak every process already there.
func TestAdoptRefusesToOverwriteAManagerThatAlreadyOwnsSessions(t *testing.T) {
	t.Parallel()
	m, _ := newFakeMux(t)
	if _, err := m.Create(context.Background(), CreateSpec{Name: "live", First: &PaneSpec{Command: []string{"x"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Adopt(&Handoff{Version: HandoffVersion, PID: 1}); err == nil {
		t.Fatal("Adopt onto a populated Mux succeeded; it must refuse rather than shadow live panes")
	}
}

// A pane carried over already dead answers about its exit from any goroutine.
//
// It is adopted with a stand-in Runner, and a Runner's exit channel is part of
// an interface the rest of the Mux asks from whichever goroutine happens to be
// holding the pane. Building that channel on the first ask would make a read
// into a write and turn two readers into a data race — the kind that costs an
// afternoon because it only appears once something starts asking.
func TestADeadAdoptedPaneReportsItsExitFromAnyGoroutine(t *testing.T) {
	m := adoptOneDeadPane(t)
	ctx := context.Background()
	info, err := m.Get(ctx, "s1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(info.Panes) != 1 || !info.Panes[0].Exited {
		t.Fatalf("want one pane, already exited: %+v", info.Panes)
	}

	runner := deadRunnerOf(t, m, "s1", "s1.p1")
	const readers = 8
	seen := make(chan bool, readers)
	start := make(chan struct{})
	for i := 0; i < readers; i++ {
		go func() {
			<-start
			select {
			case <-runner.Exited():
				seen <- true
			case <-time.After(5 * time.Second):
				seen <- false
			}
		}()
	}
	close(start)
	for i := 0; i < readers; i++ {
		if !<-seen {
			t.Fatal("a reader never saw the dead pane's exit")
		}
	}
}

// adoptOneDeadPane returns a Mux that has adopted a single already-exited pane.
func adoptOneDeadPane(t *testing.T) *Mux {
	t.Helper()
	set := layout.NewSet("main", layout.DefaultConstraints)
	if err := set.Active().Tree.Add("s1.p1", layout.Columns); err != nil {
		t.Fatal(err)
	}
	doc, err := set.Encode()
	if err != nil {
		t.Fatal(err)
	}
	m := New()
	t.Cleanup(func() { _ = m.Close() })
	if _, err := m.Adopt(&Handoff{
		Version: HandoffVersion, PID: 1,
		Sessions: []HandoffSession{{
			ID: "s1", Name: "work", BaseCols: 40, BaseRows: 5, Layout: doc, NextPane: 1,
			Panes: []HandoffPane{{
				ID: "s1.p1", Command: []string{"claude"}, Cols: 40, Rows: 5,
				PID: 4242, Exited: true, ExitErr: "exit status 2", ExitCode: 2,
			}},
		}},
	}); err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	return m
}

// deadRunnerOf reaches for the Runner standing in for an adopted dead pane.
func deadRunnerOf(t *testing.T, m *Mux, id ID, p PaneID) Runner {
	t.Helper()
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		t.Fatalf("no session %s", id)
	}
	s.mu.Lock()
	ps, ok := s.panes[p]
	s.mu.Unlock()
	if !ok {
		t.Fatalf("no pane %s", p)
	}
	return ps.runner
}
