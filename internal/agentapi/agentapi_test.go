package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
)

func TestResolve(t *testing.T) {
	list := []daemon.SessionInfo{
		{ID: "s-abc1", Name: "api"},
		{ID: "s-abc2", Name: "web"},
		{ID: "s-def3", Name: "dup"},
		{ID: "s-def4", Name: "dup"},
	}
	cases := []struct {
		ref    string
		wantID string
		err    error
	}{
		{"s-abc1", "s-abc1", nil},
		{"api", "s-abc1", nil},
		{"we", "s-abc2", nil},
		{"s-def3", "s-def3", nil}, // an id is exact even when the name is shared
		{"dup", "", ErrAmbiguous}, // two sessions share the name: never a coin flip
		{"s-abc", "", ErrAmbiguous},
		{"nope", "", ErrNotFound},
		{"", "", ErrNotFound},
	}
	for _, c := range cases {
		got, err := Resolve(list, c.ref)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("Resolve(%q) err = %v, want %v", c.ref, err, c.err)
			}
			continue
		}
		if err != nil || got.ID != c.wantID {
			t.Errorf("Resolve(%q) = %q, %v; want %q", c.ref, got.ID, err, c.wantID)
		}
	}
}

// TestResolveProcessIDs: the ids `hv -json` prints for an hv-owned agent are
// process-keyed, and must work as a reference to the session running it.
func TestResolveProcessIDs(t *testing.T) {
	list := []daemon.SessionInfo{
		{ID: "s1", Name: "api", Panes: []daemon.PaneInfo{{ID: "p1", PID: 4242}}},
		{ID: "s2", Name: "dead", Panes: []daemon.PaneInfo{{ID: "p2", PID: 5151, Exited: true}}},
		{ID: "s3", Name: "pid:7", Panes: []daemon.PaneInfo{{ID: "p3", PID: 8}}},
		{ID: "s4", Name: "shell", Panes: []daemon.PaneInfo{{ID: "p4", PID: 7}}},
	}
	cases := []struct {
		ref    string
		wantID string
		err    error
	}{
		{"pid:4242", "s1", nil},
		{"pid:4242@lq2x9k0", "s1", nil}, // the qualified form names the same live process
		{"pid:5151", "", ErrNotFound},   // a dead pane's pid may belong to anybody now
		{"pid:999", "", ErrNotFound},
		{"pid:7", "s3", nil}, // a session literally named so wins over the pid reading
	}
	for _, c := range cases {
		got, err := Resolve(list, c.ref)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("Resolve(%q) = %q, %v; want %v", c.ref, got.ID, err, c.err)
			}
			continue
		}
		if err != nil || got.ID != c.wantID {
			t.Errorf("Resolve(%q) = %q, %v; want %q", c.ref, got.ID, err, c.wantID)
		}
	}
}

// fakeConn is a daemon with a fixed session list and no screens.
type fakeConn struct{ list []daemon.SessionInfo }

func (f *fakeConn) ListSessions(context.Context) ([]daemon.SessionInfo, error) { return f.list, nil }
func (f *fakeConn) FetchSnapshot(context.Context, daemon.SnapshotFetchRequest) (daemon.SnapshotFetchResponse, error) {
	return daemon.SnapshotFetchResponse{}, errors.New("no screens here")
}
func (f *fakeConn) WritePane(context.Context, string, string, []byte, bool) (int, error) {
	return 0, errors.New("read-only")
}
func (f *fakeConn) SendPaneKey(context.Context, string, string, pane.KeyEvent) error {
	return errors.New("read-only")
}
func (f *fakeConn) CreateSession(context.Context, daemon.SessionCreateRequest) (daemon.SessionInfo, error) {
	return daemon.SessionInfo{}, errors.New("read-only")
}
func (f *fakeConn) KillSession(context.Context, string, bool) error { return errors.New("read-only") }

// TestStatusCarriesWhenTheStateBegan: a hook-decided state is dated by the
// hook's own event time, and the JSON says how long ago that was.
func TestStatusCarriesWhenTheStateBegan(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	api := &API{
		Conn: &fakeConn{list: []daemon.SessionInfo{{ID: "s1", Name: "api", Panes: []daemon.PaneInfo{{ID: "p1", PID: 10, Command: []string{"claude"}}}}}},
		Hooks: func(context.Context) []fleet.Session {
			return []fleet.Session{{ID: "hook:u", PID: 10, State: fleet.StateNeedsInput, StateReason: "hook Notification", LastChange: now.Add(-90 * time.Second)}}
		},
		Now: func() time.Time { return now },
	}
	ag, err := api.Status(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	if ag.State != StateNeedsInput || !ag.LastChange.Equal(now.Add(-90*time.Second)) || ag.SinceSeconds == nil || *ag.SinceSeconds != 90 {
		t.Fatalf("agent = %+v (since %v)", ag, ag.SinceSeconds)
	}
	b, _ := json.Marshal(ag)
	if !strings.Contains(string(b), `"lastChange":`) || !strings.Contains(string(b), `"sinceSeconds":90`) {
		t.Fatalf("JSON lacks the additive fields: %s", b)
	}
	// Unknown when nothing dates it: absent, not zero.
	b, _ = json.Marshal(Agent{ID: "s1"})
	if strings.Contains(string(b), "lastChange") || strings.Contains(string(b), "sinceSeconds") {
		t.Fatalf("an undated agent must omit both fields: %s", b)
	}
}

func TestConditions(t *testing.T) {
	cases := map[Condition]map[string]bool{
		ForWaiting: {StateNeedsInput: true, StateLimitReached: true, StateIdle: false, StateWorking: false, StateExited: false},
		ForIdle:    {StateIdle: true, StateDone: true, StateNeedsInput: false, StateExited: false, StateUnknown: false},
		ForDone:    {StateExited: true, StateGone: true, StateIdle: false, StateDone: false},
		ForStopped: {StateIdle: true, StateNeedsInput: true, StateExited: true, StateGone: true, StateWorking: false, StateUnknown: false},
	}
	for c, states := range cases {
		for s, want := range states {
			if got := c.Holds(s); got != want {
				t.Errorf("%s.Holds(%s) = %v, want %v", c, s, got, want)
			}
		}
	}
	if ForAnyChange.Holds(StateIdle) {
		t.Error("any-change has no level form and must never hold on its own")
	}
	if c, err := ParseCondition(""); err != nil || c != ForStopped {
		t.Errorf("ParseCondition(\"\") = %q, %v; want the stopped default", c, err)
	}
	if c, err := ParseCondition(" Waiting "); err != nil || c != ForWaiting {
		t.Errorf("ParseCondition is not forgiving of case and space: %q, %v", c, err)
	}
	// #109: the help's own example, `-for needs_input`, was refused.
	if c, err := ParseCondition("needs_input"); err != nil || c != ForNeedsInput {
		t.Errorf("ParseCondition(needs_input) = %q, %v", c, err)
	}
	if !ForNeedsInput.Holds(StateNeedsInput) || ForNeedsInput.Holds(StateLimitReached) || ForNeedsInput.Holds(StateIdle) {
		t.Error("needs_input must hold on exactly the needs_input state")
	}
	if !ForLimitReached.Holds(StateLimitReached) || ForLimitReached.Holds(StateNeedsInput) {
		t.Error("limit_reached must hold on exactly the limit_reached state")
	}
	if _, err := ParseCondition("finished"); !errors.Is(err, ErrBadInput) {
		t.Errorf("an unknown condition must be ErrBadInput, got %v", err)
	}
}

func TestBucketFor(t *testing.T) {
	for state, want := range map[string]string{
		StateNeedsInput: BucketWaiting, StateLimitReached: BucketWaiting,
		StateIdle: BucketFinished, StateDone: BucketFinished,
		StateWorking: BucketWorking, StateUnknown: BucketUnknown, "bogus": BucketUnknown,
		StateExited: BucketExited, StateGone: BucketExited,
	} {
		if got := bucketFor(state); got != want {
			t.Errorf("bucketFor(%s) = %s, want %s", state, got, want)
		}
	}
}

func TestCommOf(t *testing.T) {
	for in, want := range map[string]string{
		"claude":                              "claude",
		"/usr/local/bin/claude":               "claude",
		`C:\Users\me\AppData\npm\claude.cmd`:  "claude",
		`C:\Program Files\codex\codex.exe`:    "codex",
		"/home/u/.local/share/claude/v/2.1.0": "2.1.0",
	} {
		if got := commOf(in); got != want {
			t.Errorf("commOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAgentJSONShape pins the documented field names. A rename here is a
// breaking change for every script that reads `hv status -json`.
func TestAgentJSONShape(t *testing.T) {
	code := 7
	b, err := json.Marshal(Agent{ID: "s1", Name: "n", PaneID: "p1", State: StateExited, Bucket: BucketExited, Why: "w", Source: SourceExit, Exited: true, ExitCode: &code})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"id", "name", "paneId", "cwd", "harness", "state", "bucket", "why", "source", "exited", "exitCode", "attached"} {
		if _, ok := m[k]; !ok {
			t.Errorf("Agent JSON lacks %q: %s", k, b)
		}
	}
	b, _ = json.Marshal(Agent{ID: "s1"})
	m = nil
	_ = json.Unmarshal(b, &m)
	if _, ok := m["exitCode"]; ok {
		t.Errorf("exitCode must be absent for a live agent (0 is a real status): %s", b)
	}
	b, _ = json.Marshal(WaitResult{Schema: Schema, Condition: ForIdle, Agents: []Agent{}})
	if !strings.Contains(string(b), `"schema":1`) || !strings.Contains(string(b), `"timedOut":false`) {
		t.Errorf("WaitResult JSON: %s", b)
	}
}

func TestScreenTextAndANSI(t *testing.T) {
	bold := pane.Style{Attrs: pane.AttrBold, Fg: pane.Indexed(1)}
	row := pane.RowFromCells([]pane.Cell{
		{Content: "界", Width: 2}, {Width: 0}, {Content: "a", Width: 1, Style: bold}, {Content: "b", Width: 1},
	})
	snap := &pane.Snapshot{Cols: 10, Rows: 2, Grid: []pane.Row{row, {}}}
	got := ScreenText(snap)
	if len(got) != 2 || got[0] != "界ab" || got[1] != "" {
		t.Fatalf("ScreenText = %q; a wide cell's continuation must paint nothing", got)
	}
	ansi := RowANSI(row, 10)
	if want := "界\x1b[0;1;31ma\x1b[0mb"; ansi != want {
		t.Fatalf("RowANSI = %q, want %q", ansi, want)
	}
	rgb := pane.RowFromCells([]pane.Cell{{Content: "x", Width: 1, Style: pane.Style{Bg: pane.RGB(1, 2, 3), Fg: pane.Indexed(200)}}})
	if got, want := RowANSI(rgb, 5), "\x1b[0;38;5;200;48;2;1;2;3mx\x1b[0m"; got != want {
		t.Fatalf("RowANSI(rgb) = %q, want %q", got, want)
	}
}
