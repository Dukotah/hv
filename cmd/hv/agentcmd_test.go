package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/awake"
	"github.com/Dukotah/hv/internal/daemon"
)

// TestParseInterleaved pins the argument shapes docs/AGENT-API.md promises:
// flags before, between and after positionals, and "--" ending flag parsing so
// text that looks like a flag is still text.
func TestParseInterleaved(t *testing.T) {
	cases := []struct {
		args      []string
		pos       []string
		lines     int
		noSubmit  bool
		wantError bool
	}{
		{[]string{"api"}, []string{"api"}, 0, false, false},
		{[]string{"api", "-lines", "5"}, []string{"api"}, 5, false, false},
		{[]string{"-lines", "5", "api"}, []string{"api"}, 5, false, false},
		{[]string{"api", "-no-submit", "hello", "world"}, []string{"api", "hello", "world"}, 0, true, false},
		{[]string{"api", "--", "-lines", "is", "text"}, []string{"api", "-lines", "is", "text"}, 0, false, false},
		{[]string{"api", "-no-submit", "--", "--"}, []string{"api", "--"}, 0, true, false},
		{[]string{"api", "-"}, []string{"api", "-"}, 0, false, false},
		{[]string{"api", "-bogus"}, nil, 0, false, true},
	}
	for _, c := range cases {
		fs := newFlagSet("t")
		fs.SetOutput(discard{})
		lines := fs.Int("lines", 0, "")
		noSubmit := fs.Bool("no-submit", false, "")
		pos, err := parseInterleaved(fs, c.args)
		if c.wantError {
			if err == nil {
				t.Errorf("%q: want a parse error", c.args)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.args, err)
			continue
		}
		if !reflect.DeepEqual(pos, c.pos) || *lines != c.lines || *noSubmit != c.noSubmit {
			t.Errorf("%q: pos=%q lines=%d noSubmit=%v; want %q %d %v", c.args, pos, *lines, *noSubmit, c.pos, c.lines, c.noSubmit)
		}
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// TestExitCodes pins the documented exit codes.
func TestExitCodes(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{nil, exitOK},
		{fmt.Errorf("x: %w", daemon.ErrNotRunning), exitNotFound},
		{fmt.Errorf("x: %w", agentapi.ErrNotFound), exitNotFound},
		{fmt.Errorf("x: %w", agentapi.ErrAmbiguous), exitNotFound},
		{fmt.Errorf("x: %w", agentapi.ErrRefused), exitRefused},
		{fmt.Errorf("x: %w", agentapi.ErrTimeout), exitTimeout},
		{fmt.Errorf("x: %w", agentapi.ErrBadInput), exitUsage},
		{fmt.Errorf("x: %w", agentapi.ErrDelivery), exitError},
		{errors.New("anything else"), exitError},
	}
	for _, c := range cases {
		if got := exitFor(c.err); got != c.want {
			t.Errorf("exitFor(%v) = %d, want %d", c.err, got, c.want)
		}
	}
	// The values themselves are the contract.
	if exitOK != 0 || exitError != 1 || exitUsage != 2 || exitNotFound != 3 || exitRefused != 4 || exitTimeout != 5 {
		t.Fatal("an exit code changed value: that breaks every script using hv's agent API")
	}
}

func TestUsageCommandsNeedArgs(t *testing.T) {
	if got := runPeek(nil); got != exitUsage {
		t.Errorf("peek with no agent = %d, want %d", got, exitUsage)
	}
	// -grep's pattern is checked before any daemon is dialled.
	for _, args := range [][]string{
		{"api", "-regex"},
		{"api", "-grep", "(", "-regex"},
		{"api", "-grep", "x", "-ansi"},
	} {
		if got := runPeek(args); got != exitUsage {
			t.Errorf("peek %q = %d, want %d", args, got, exitUsage)
		}
	}
	if got := runSend([]string{"only-an-agent"}); got != exitUsage {
		t.Errorf("send with no text = %d, want %d", got, exitUsage)
	}
	if got := runWait([]string{"-for", "finished"}); got != exitUsage {
		t.Errorf("wait with an unknown condition = %d, want %d", got, exitUsage)
	}
}

func TestGrepLinesPrintsEachLineOnce(t *testing.T) {
	g := &agentapi.Grep{Matches: []agentapi.GrepMatch{
		{Line: -2, Text: "a x x"}, {Line: -2, Col: 4, Text: "a x x"}, {Line: 0, Text: "x"},
	}}
	if got := grepLines(g); len(got) != 2 || got[0] != "a x x" || got[1] != "x" {
		t.Fatalf("grepLines = %q", got)
	}
}

func TestFleetStatusShowsMissingHold(t *testing.T) {
	fake := awake.NewFake()
	mgr := awake.NewManager(fake)
	defer mgr.Close()
	if err := mgr.SetMode(awake.ModeOn); err != nil {
		t.Fatal(err)
	}
	if err := fake.Release(); err != nil {
		t.Fatal(err)
	} // The mechanism lost its hold.
	state := keepAwakeStatus(mgr.Status())
	doc := statusDoc{Schema: agentapi.Schema, Daemon: true, Agents: []agentapi.Agent{{Name: "builder"}}, KeepAwake: &state}
	var out bytes.Buffer
	printFleetStatus(&out, doc)
	if !strings.Contains(out.String(), "builder") || !strings.HasSuffix(out.String(), mgr.Status().Line()+"\n") || !strings.Contains(out.String(), "NOT held") {
		t.Fatalf("fleet status: %q", out.String())
	}
	out.Reset()
	if err := writeJSON(&out, doc); err != nil {
		t.Fatal(err)
	}
	var got struct {
		KeepAwake struct {
			Mode   string `json:"mode"`
			Held   *bool  `json:"held"`
			Wanted bool   `json:"wanted"`
		} `json:"keepAwake"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	status := got.KeepAwake
	if status.Mode != "on" || !status.Wanted || status.Held == nil || *status.Held {
		t.Fatalf("status: %s", out.String())
	}
	if fake.Acquires() != 1 {
		t.Fatal("reading status reacquired a hold")
	}
}

func TestFleetStatusWithoutAgents(t *testing.T) {
	state := keepAwakeStatus(awake.Status{Mode: awake.ModeOff})
	doc := statusDoc{Schema: agentapi.Schema, Daemon: true, Agents: []agentapi.Agent{}, KeepAwake: &state}
	var out bytes.Buffer
	printFleetStatus(&out, doc)
	if out.String() != "no agents\nkeep-awake: off\n" {
		t.Fatalf("empty fleet: %q", out.String())
	}
	doc.KeepAwake = nil
	out.Reset()
	if err := writeJSON(&out, doc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "keepAwake") {
		t.Fatalf("invented keep-awake data: %s", out.String())
	}
}

func TestReadKeepAwakeStatusFromStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keep-awake.json")

	// Missing file -> keep-awake: off.
	got := readKeepAwakeStatus(path)
	if got.Mode != "off" || got.Held || got.Wanted || got.Line != "keep-awake: off" {
		t.Fatalf("missing file: %+v", got)
	}

	// Live owner writes held status and transitions cleanly to off when closed.
	fake := awake.NewFake()
	mgr := awake.NewManager(fake, awake.WithStateFile(path))
	defer mgr.Close()
	if err := mgr.SetMode(awake.ModeOn); err != nil {
		t.Fatal(err)
	}
	got = readKeepAwakeStatus(path)
	if got.Mode != "on" || !got.Held || !got.Wanted || !strings.Contains(got.Line, "held via fake") {
		t.Fatalf("live held owner: %+v", got)
	}

	// Mechanism loss caught by Observe surfaces as NOT held.
	fake.AcquireErr = errors.New("holder died")
	_ = fake.Release()
	_ = mgr.Observe(nil)
	got = readKeepAwakeStatus(path)
	if got.Mode != "on" || got.Held || !got.Wanted || !strings.Contains(got.Line, "NOT held") {
		t.Fatalf("lost hold: %+v", got)
	}

	// Owner exit removes file -> off again.
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	got = readKeepAwakeStatus(path)
	if got.Mode != "off" || got.Held || got.Line != "keep-awake: off" {
		t.Fatalf("after owner exit: %+v", got)
	}

	// Malformed state file -> off.
	if err := os.WriteFile(path, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = readKeepAwakeStatus(path)
	if got.Mode != "off" || got.Line != "keep-awake: off" {
		t.Fatalf("malformed file: %+v", got)
	}
}

type releaseSpy struct {
	*awake.Fake
	onRelease func()
}

func (s *releaseSpy) Release() error {
	if s.onRelease != nil {
		s.onRelease()
	}
	return s.Fake.Release()
}

func TestRunKeepAwakeStateFileLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keep-awake.json")
	newFake := func(awake.Config) awake.Inhibitor { return awake.NewFake() }

	// No mode: asks without writing or touching any state file.
	var out, errOut bytes.Buffer
	if code := runKeepAwakeWith(t.Context(), nil, &out, &errOut, newFake, path); code != 0 {
		t.Fatalf("no-mode exit = %d, stderr=%q", code, errOut.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("no-mode created state file: %v", err)
	}

	// Invalid mode: exits 2 without writing a state file.
	out.Reset()
	errOut.Reset()
	if code := runKeepAwakeWith(t.Context(), []string{"bogus"}, &out, &errOut, newFake, path); code != 2 {
		t.Fatalf("invalid-mode exit = %d, want 2", code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid mode created state file: %v", err)
	}

	// Valid mode: writes live state while running and removes it on exit.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	var seen awake.Status
	var seenOK bool
	spy := &releaseSpy{
		Fake: awake.NewFake(),
		onRelease: func() {
			if ctx.Err() == nil {
				t.Error("keep-awake on released the hold before cancellation")
			}
			seen, seenOK = awake.ReadState(path)
		},
	}
	out.Reset()
	errOut.Reset()
	if code := runKeepAwakeWith(ctx, []string{"on"}, &out, &errOut, func(awake.Config) awake.Inhibitor { return spy }, path); code != 0 {
		t.Fatalf("mode on exit = %d, stderr=%q", code, errOut.String())
	}
	if !seenOK || seen.Mode != awake.ModeOn || !seen.Held || !seen.Wanted {
		t.Fatalf("state during run: st=%+v ok=%v", seen, seenOK)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("state file still present after runKeepAwake exit: %v", err)
	}
}
