package agentapi_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/agentapi/agentapitest"
	"github.com/Dukotah/hv/internal/respond"
	"github.com/Dukotah/hv/internal/worktree"
)

// TestMain lets the test binary double as the fake agent the end-to-end tests
// drive (see agentapitest.FakeAgent).
func TestMain(m *testing.M) { agentapitest.Main(m) }

// TestEndToEndDriveAFakeAgent is the agent API's whole claim, against the
// shipping daemon over a real socket and a real PTY: start an agent, wait for
// it to be ready, read its screen, give it a task, wait for the end of that
// task, see it block on a question, be refused when typing into the question,
// answer it with force, see the paste gate hold, and see it gone once stopped.
func TestEndToEndDriveAFakeAgent(t *testing.T) {
	cmd, dir, _, reg := agentapitest.FakeAgent(t)
	d := agentapitest.StartDaemon(t)
	api := &agentapi.API{Conn: d.Dial(t), Registry: reg, DefaultCommand: cmd}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Nothing running: an empty list, not an error.
	if list, err := api.List(ctx); err != nil || len(list) != 0 {
		t.Fatalf("List on an empty daemon = %v, %v", list, err)
	}

	st, err := api.Start(ctx, agentapi.StartOptions{Dir: dir, Name: "worker", Cols: 80, Rows: 20})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st.Agent.ID == "" || st.Agent.Harness != "fakeagent" {
		t.Fatalf("Start returned %+v; want an agent identified as fakeagent", st.Agent)
	}

	// 1. It becomes idle.
	w := mustWait(t, api, agentapi.WaitOptions{Refs: []string{"worker"}, For: agentapi.ForIdle, Timeout: 15 * time.Second, Interval: 100 * time.Millisecond})
	if w.Agent.State != agentapi.StateIdle || w.Agent.Source != agentapi.SourceScreen {
		t.Fatalf("waited for idle and got %+v", w.Agent)
	}

	// 2. Peek reads its screen without attaching.
	scr, err := api.Peek(ctx, "worker", agentapi.PeekOptions{})
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if !contains(scr.Lines, "READY>") || scr.Cols != 80 || scr.Schema != agentapi.Schema {
		t.Fatalf("Peek = %+v; want the READY> prompt on an 80-column screen", scr)
	}
	if n := len(scr.Lines); n > 0 && strings.TrimSpace(scr.Lines[n-1]) == "" {
		t.Errorf("Peek kept a trailing blank row: %q", scr.Lines)
	}
	if one, _ := api.Peek(ctx, "worker", agentapi.PeekOptions{Lines: 1}); len(one.Lines) != 1 || !strings.Contains(one.Lines[0], "READY>") {
		t.Errorf("Peek -lines 1 = %q, want only the prompt line", one.Lines)
	}
	if g, err := api.Peek(ctx, "worker", agentapi.PeekOptions{Grep: "ready>"}); err != nil || g.Grep == nil ||
		len(g.Grep.Matches) == 0 || !strings.Contains(g.Grep.Matches[0].Text, "READY>") {
		t.Errorf("Peek -grep ready> = %+v, %v; want the prompt line, found case-insensitively", g.Grep, err)
	}

	// 3. Send a task. The confirm window sees it start working, which is what
	//    makes the level-triggered wait below mean "the end of THIS task".
	sr, err := api.Send(ctx, "worker", "hello world", agentapi.SendOptions{Confirm: 3 * time.Second, Poll: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !sr.Sent || !sr.Submitted || !sr.Confirmed || sr.StateAfter != agentapi.StateWorking {
		t.Fatalf("Send = %+v; want sent, submitted and confirmed working", sr)
	}
	mustWait(t, api, agentapi.WaitOptions{Refs: []string{st.Agent.ID}, For: agentapi.ForIdle, Timeout: 15 * time.Second, Interval: 100 * time.Millisecond})
	if scr, _ = api.Peek(ctx, "worker", agentapi.PeekOptions{}); !contains(scr.Lines, "done: hello world") {
		t.Fatalf("after the task the screen is %q, want \"done: hello world\"", scr.Lines)
	}

	// 4. Sending while it works is refused, and types nothing.
	if _, err := api.Send(ctx, "worker", "second task", agentapi.SendOptions{}); err != nil {
		t.Fatalf("Send second: %v", err)
	}
	waitState(t, api, "worker", agentapi.StateWorking)
	if _, err := api.Send(ctx, "worker", "interrupting", agentapi.SendOptions{}); !errors.Is(err, agentapi.ErrRefused) {
		t.Fatalf("Send into a working agent: err = %v, want ErrRefused", err)
	}
	mustWait(t, api, agentapi.WaitOptions{Refs: []string{"worker"}, For: agentapi.ForIdle, Timeout: 15 * time.Second, Interval: 100 * time.Millisecond})
	if scr, _ = api.Peek(ctx, "worker", agentapi.PeekOptions{}); !contains(scr.Lines, "done: second task") {
		t.Fatalf("screen %q: the refused send must not have reached the agent", scr.Lines)
	}

	// 5. A question: wait -for waiting sees it, peek reads it, a plain send is
	//    refused, a forced one answers it.
	if _, err := api.Send(ctx, "worker", "ask", agentapi.SendOptions{}); err != nil {
		t.Fatalf("Send ask: %v", err)
	}
	w = mustWait(t, api, agentapi.WaitOptions{For: agentapi.ForWaiting, Timeout: 15 * time.Second, Interval: 100 * time.Millisecond})
	if w.Agent.Name != "worker" || w.Agent.State != agentapi.StateNeedsInput || w.Agent.Bucket != agentapi.BucketWaiting {
		t.Fatalf("wait -for waiting = %+v", w.Agent)
	}
	scr, _ = api.Peek(ctx, "worker", agentapi.PeekOptions{})
	if scr.Prompt == nil || scr.Prompt.Kind != "approval" {
		t.Fatalf("peek on a blocked agent has no prompt: %+v", scr)
	}
	if _, err := api.Send(ctx, "worker", "1", agentapi.SendOptions{}); !errors.Is(err, agentapi.ErrRefused) {
		t.Fatalf("Send into an approval prompt without force: err = %v, want ErrRefused", err)
	}
	if res, err := api.Send(ctx, "worker", "1", agentapi.SendOptions{Force: true}); err != nil || !res.Forced {
		t.Fatalf("forced Send = %+v, %v", res, err)
	}
	mustWait(t, api, agentapi.WaitOptions{Refs: []string{"worker"}, For: agentapi.ForIdle, Timeout: 15 * time.Second, Interval: 100 * time.Millisecond})
	if scr, _ = api.Peek(ctx, "worker", agentapi.PeekOptions{}); !contains(scr.Lines, "answered: 1") {
		t.Fatalf("screen after the answer: %q", scr.Lines)
	}

	// 6. THE PASTE GATE: sh never switches bracketed paste on, so a multi-line
	//    message would arrive as one submit per line. Refused, even forced.
	_, err = api.Send(ctx, "worker", "line one\nline two", agentapi.SendOptions{Force: true})
	if !errors.Is(err, agentapi.ErrRefused) || !errors.Is(err, respond.ErrNoBracketedPaste) {
		t.Fatalf("multi-line Send into a pane without DECSET 2004: err = %v, want the paste-gate refusal", err)
	}
	// Unsafe text is bad input, not a refusal.
	if _, err := api.Send(ctx, "worker", "evil\x1b[201~", agentapi.SendOptions{}); !errors.Is(err, agentapi.ErrBadInput) {
		t.Fatalf("Send with an escape: err = %v, want ErrBadInput", err)
	}

	// 7. A timeout is ErrTimeout with the last readings.
	w, err = api.Wait(ctx, agentapi.WaitOptions{Refs: []string{"worker"}, For: agentapi.ForWaiting, Timeout: 400 * time.Millisecond, Interval: 100 * time.Millisecond})
	if !errors.Is(err, agentapi.ErrTimeout) || !w.TimedOut || len(w.Agents) != 1 {
		t.Fatalf("Wait that cannot match: %+v, %v; want a timeout", w, err)
	}

	// 8. Edge: the agent is idle now, so an edge wait for idle must NOT match
	//    until it has worked and come back.
	edgeDone := make(chan agentapi.WaitResult, 1)
	go func() {
		r, _ := api.Wait(ctx, agentapi.WaitOptions{Refs: []string{"worker"}, For: agentapi.ForIdle, Edge: true, Timeout: 20 * time.Second, Interval: 100 * time.Millisecond})
		edgeDone <- r
	}()
	select {
	case r := <-edgeDone:
		t.Fatalf("an edge wait matched an agent that was already idle: %+v", r)
	case <-time.After(700 * time.Millisecond):
	}
	if _, err := api.Send(ctx, "worker", "third", agentapi.SendOptions{}); err != nil {
		t.Fatalf("Send third: %v", err)
	}
	select {
	case r := <-edgeDone:
		if !r.Matched || r.Previous != agentapi.StateWorking {
			t.Fatalf("edge wait = %+v; want a match coming from working", r)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the edge wait never saw the agent come back to idle")
	}

	// 9. any-change sees the agent exit; done sees it gone once stopped.
	changed := make(chan agentapi.WaitResult, 1)
	go func() {
		r, _ := api.Wait(ctx, agentapi.WaitOptions{For: agentapi.ForAnyChange, Timeout: 20 * time.Second, Interval: 100 * time.Millisecond})
		changed <- r
	}()
	time.Sleep(300 * time.Millisecond) // let the baseline be taken
	if _, err := api.Send(ctx, "worker", "exit", agentapi.SendOptions{}); err != nil {
		t.Fatalf("Send exit: %v", err)
	}
	r := <-changed
	if !r.Matched || r.Agent.State != agentapi.StateExited || r.Agent.ExitCode == nil || *r.Agent.ExitCode != 7 {
		t.Fatalf("any-change after exit = %+v", r.Agent)
	}
	// The status said how it ended and when: a non-zero exit reads as a
	// failure, dated by the daemon's own observation of the exit.
	if ex, err := api.Status(ctx, "worker"); err != nil || !strings.HasPrefix(ex.Why, "failed: exit 7") || ex.LastChange.IsZero() || ex.SinceSeconds == nil {
		t.Fatalf("status after exit = %+v, %v", ex, err)
	}
	if _, err := api.Send(ctx, "worker", "hello?", agentapi.SendOptions{Force: true}); !errors.Is(err, agentapi.ErrRefused) {
		t.Fatalf("Send to an exited agent: %v, want ErrRefused", err)
	}
	// Its last screen is still readable.
	if scr, err = api.Peek(ctx, "worker", agentapi.PeekOptions{}); err != nil || !contains(scr.Lines, "bye") {
		t.Fatalf("peek after exit = %q, %v", scr.Lines, err)
	}

	gone := make(chan agentapi.WaitResult, 1)
	go func() {
		r, _ := api.Wait(ctx, agentapi.WaitOptions{Refs: []string{st.Agent.ID}, For: agentapi.ForAnyChange, Timeout: 20 * time.Second, Interval: 100 * time.Millisecond})
		gone <- r
	}()
	time.Sleep(300 * time.Millisecond)
	if _, err := api.Stop(ctx, "worker", true); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if r := <-gone; !r.Matched || r.Agent.State != agentapi.StateGone {
		t.Fatalf("wait after stop = %+v", r.Agent)
	}
	if _, err := api.Status(ctx, "worker"); !errors.Is(err, agentapi.ErrNotFound) {
		t.Fatalf("Status after stop: %v, want ErrNotFound", err)
	}
}

// TestEndToEndStartWithPrompt: a prompt handed to Start is typed in once the
// agent is ready, not before.
func TestEndToEndStartWithPrompt(t *testing.T) {
	cmd, dir, _, reg := agentapitest.FakeAgent(t)
	d := agentapitest.StartDaemon(t)
	api := &agentapi.API{Conn: d.Dial(t), Registry: reg, DefaultCommand: cmd}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := api.Start(ctx, agentapi.StartOptions{Dir: dir, Prompt: "first job", ReadyTimeout: 15 * time.Second})
	if err != nil || !st.PromptSent {
		t.Fatalf("Start with a prompt = %+v, %v", st, err)
	}
	mustWait(t, api, agentapi.WaitOptions{Refs: []string{st.Agent.ID}, For: agentapi.ForIdle, Timeout: 15 * time.Second, Interval: 100 * time.Millisecond})
	scr, _ := api.Peek(ctx, st.Agent.ID, agentapi.PeekOptions{})
	if !contains(scr.Lines, "done: first job") {
		t.Fatalf("screen = %q, want the first job done", scr.Lines)
	}

	// An unidentified command never reads as ready: the prompt is not sent,
	// and Start says why at once rather than after the whole ready timeout.
	began := time.Now()
	st2, err := api.Start(ctx, agentapi.StartOptions{Dir: dir, Name: "plain", Command: agentapitest.UnidentifiedAgent(t), Prompt: "echo hi", ReadyTimeout: 30 * time.Second})
	if err != nil || st2.PromptSent || st2.PromptError == "" {
		t.Fatalf("Start of an unidentified agent with a prompt = %+v, %v", st2, err)
	}
	if time.Since(began) > 10*time.Second {
		t.Errorf("Start waited %s for an agent that can never read as ready", time.Since(began))
	}
}

func mustWait(t *testing.T, api *agentapi.API, o agentapi.WaitOptions) agentapi.WaitResult {
	t.Helper()
	r, err := api.Wait(context.Background(), o)
	if err != nil || !r.Matched || r.Agent == nil {
		t.Fatalf("Wait(%+v) = %+v, %v", o, r, err)
	}
	return r
}

func waitState(t *testing.T, api *agentapi.API, ref, state string) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		if ag, err := api.Status(context.Background(), ref); err == nil && ag.State == state {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s never reached %s", ref, state)
}

func contains(lines []string, sub string) bool {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

// TestEndToEndStartInWorktree: Start with a worktree runs the agent in a new
// git worktree of the repository, reports it, and stopping the agent leaves
// the worktree where it is: the work in it may not be committed.
func TestEndToEndStartInWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	cmd, _, _, reg := agentapitest.FakeAgent(t)
	repo := t.TempDir()
	if d, err := filepath.EvalSymlinks(repo); err == nil {
		repo = d
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.email=hv@example.invalid", "-c", "user.name=hv", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "first"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	d := agentapitest.StartDaemon(t)
	api := &agentapi.API{Conn: d.Dial(t), Registry: reg, DefaultCommand: cmd}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := api.Start(ctx, agentapi.StartOptions{Dir: repo, Name: "api", Worktree: &worktree.CreateOptions{}})
	if err != nil {
		t.Fatalf("Start in a worktree: %v", err)
	}
	w := st.Agent.Worktree
	if w == nil || w.Name != "api" || w.Branch != "hv/api" || st.Agent.CWD != w.Path || st.Agent.Name != "api" {
		t.Fatalf("Start = %+v (worktree %+v); want agent api in worktree api on hv/api", st.Agent, w)
	}
	if got, err := api.Status(ctx, st.Agent.ID); err != nil || got.Worktree == nil || got.Worktree.Branch != "hv/api" {
		t.Errorf("Status does not show the worktree: %+v, %v", got, err)
	}
	// A second agent with the same name gets a worktree of its own.
	st2, err := api.Start(ctx, agentapi.StartOptions{Dir: repo, Name: "api", Worktree: &worktree.CreateOptions{}})
	if err != nil || st2.Agent.Worktree == nil || st2.Agent.Worktree.Name != "api-2" {
		t.Fatalf("second Start = %+v, %v; want worktree api-2", st2.Agent, err)
	}
	// A name asked for that is taken is refused, not reused.
	if _, err := api.Start(ctx, agentapi.StartOptions{Dir: repo, Worktree: &worktree.CreateOptions{Name: "api"}}); !errors.Is(err, agentapi.ErrBadInput) {
		t.Errorf("Start in a taken worktree name = %v; want ErrBadInput", err)
	}
	for _, id := range []string{st.Agent.ID, st2.Agent.ID} {
		if _, err := api.Stop(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(w.Path); err != nil {
		t.Errorf("stopping the agent removed its worktree: %v", err)
	}
}

func TestWorktreeName(t *testing.T) {
	for _, tc := range []struct {
		session string
		cmd     []string
		want    string
	}{
		{"api", nil, "api"},
		{"", []string{`C:\bin\claude.exe`}, "claude"},
		{"", []string{"/usr/bin/codex"}, "codex"},
		{"fix the login bug!", nil, "fix-the-login-bug"},
		{"..", nil, "agent"},
		{"", nil, "agent"},
	} {
		if got := agentapi.WorktreeName(tc.session, tc.cmd); got != tc.want {
			t.Errorf("WorktreeName(%q, %q) = %q, want %q", tc.session, tc.cmd, got, tc.want)
		}
	}
}
