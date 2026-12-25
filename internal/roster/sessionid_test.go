package roster

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/hook"
	"github.com/Dukotah/hv/internal/session"
)

// TestMain keeps every test in this package away from the user's real hook
// state: FromSessions reads it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "hv-roster-hooks-*")
	if err != nil {
		panic(err)
	}
	os.Setenv(hook.StateDirEnv, dir)
	// And from Claude Code's real pid files (sessionfile.go): a test that
	// wants some sets CLAUDE_CONFIG_DIR itself.
	os.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "claude"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const (
	idA   = "0f8e2c1a-1b4d-43be-a22a-8fbdfed119ec"
	idB   = "7c1d9b44-c3ef-4123-896e-8bfb93d25c23"
	idOld = "11111111-2222-4333-8444-555555555555"
)

// liveProcesses are two processes that exist for the whole test, whose start
// times this platform can read: the test binary and whoever ran it.
func liveProcesses(t *testing.T) (int, int) {
	t.Helper()
	a, b := os.Getpid(), os.Getppid()
	for _, pid := range []int{a, b} {
		if _, ok := hook.ProcessStart(pid); !ok {
			t.Skip("this platform cannot read a process start time, so hooks carry no pid")
		}
	}
	return a, b
}

// claudeConversations makes Claude Code's saved conversations for dir.
func claudeConversations(t *testing.T, dir string, ids ...string) {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	claudeConversationsIn(t, cfg, dir, ids...)
}

// claudeConversationsIn makes them under the Claude config directory cfg.
func claudeConversationsIn(t *testing.T, cfg, dir string, ids ...string) {
	t.Helper()
	key := filepath.Join(cfg, "projects", agents.ClaudeProjectKey(dir))
	if err := os.MkdirAll(key, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := os.WriteFile(filepath.Join(key, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func hookStore(t *testing.T) *hook.Store {
	t.Helper()
	d := t.TempDir()
	t.Setenv(hook.StateDirEnv, d)
	return &hook.Store{Dir: d}
}

func writeHook(t *testing.T, s *hook.Store, e hook.Entry) {
	t.Helper()
	if err := s.Write(e); err != nil {
		t.Fatal(err)
	}
}

// Issue #31: two Claude agents in one folder both came back with --continue,
// that is as the folder's most recent conversation, so one of them reopened
// the other's conversation while it was still held open.
func TestTwoAgentsInOneFolderComeBackAsTheirOwnConversations(t *testing.T) {
	pa, pb := liveProcesses(t)
	dir := filepath.Join(t.TempDir(), "api")
	claudeConversations(t, dir, idA, idB, idOld)
	s := hookStore(t)
	now := time.Now()
	// Agent A was in idOld before a /clear; its newest report decides.
	writeHook(t, s, hook.Entry{SessionID: idOld, PID: pa, CWD: dir, Event: "Stop", At: now.Add(-time.Minute)})
	writeHook(t, s, hook.Entry{SessionID: idA, PID: pa, CWD: dir, Event: "Stop", At: now})
	writeHook(t, s, hook.Entry{SessionID: idB, PID: pb, CWD: dir, Event: "Stop", At: now.Add(-time.Second)})

	list := FromSessions([]session.Info{
		{ID: "s1", Name: "one", Panes: []session.PaneInfo{{ID: "p1", Pid: pa, Command: []string{"claude"}, Dir: dir}}},
		{ID: "s2", Name: "two", Panes: []session.PaneInfo{{ID: "p1", Pid: pb, Command: []string{"claude", "--dangerously-skip-permissions"}, Dir: dir}}},
	})
	if len(list) != 2 {
		t.Fatalf("roster = %v", list)
	}
	want := [][]string{
		{"claude", "--resume", idA},
		{"claude", "--dangerously-skip-permissions", "--resume", idB},
	}
	for i, e := range list {
		if got := ResumeCommand(e); !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("%s comes back as %v, want %v", e.Name, got, want[i])
		}
	}
}

func TestFromDaemonKnowsTheConversationToo(t *testing.T) {
	pa, _ := liveProcesses(t)
	s := hookStore(t)
	writeHook(t, s, hook.Entry{SessionID: idA, PID: pa, Event: "Stop"})
	list := FromDaemon(daemonList(pa))
	if len(list) != 1 || list[0].SessionID != idA || list[0].PID != pa || list[0].Started == 0 {
		t.Fatalf("FromDaemon = %+v", list)
	}
}

func TestTheConversationIsUnknownUnlessTheHooksSaySo(t *testing.T) {
	pa, pb := liveProcesses(t)
	start, _ := hook.ProcessStart(pa)
	for _, c := range []struct {
		name  string
		hooks []hook.Entry
		cmd   []string
		want  string
	}{
		{"no hooks", nil, []string{"claude"}, ""},
		{"another process's conversation", []hook.Entry{{SessionID: idB, PID: pb}}, []string{"claude"}, ""},
		{"a recycled pid", []hook.Entry{{SessionID: idA, PID: pa, StartTicks: start + 1}}, []string{"claude"}, ""},
		{"the newest report says it ended", []hook.Entry{
			{SessionID: idOld, PID: pa, At: time.Now().Add(-time.Minute)},
			{SessionID: idA, PID: pa, Ended: true, At: time.Now()},
		}, []string{"claude"}, ""},
		{"another harness's report", []hook.Entry{{SessionID: idA, PID: pa, Harness: "codex"}}, []string{"claude"}, ""},
		{"an agent with no resume by id", []hook.Entry{{SessionID: idA, PID: pa}}, []string{"codex"}, ""},
		{"a matching start time", []hook.Entry{{SessionID: idA, PID: pa, StartTicks: start}}, []string{"claude"}, idA},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := hookStore(t)
			for _, e := range c.hooks {
				writeHook(t, s, e)
			}
			list := FromSessions([]session.Info{{ID: "s1", Panes: []session.PaneInfo{{ID: "p1", Pid: pa, Command: c.cmd, Dir: "/a"}}}})
			if len(list) != 1 || list[0].SessionID != c.want {
				t.Fatalf("roster = %+v, want session %q", list, c.want)
			}
		})
	}
}

// A hook reports the agent process; the pane's own process may be a launcher
// one level up (claude.cmd under cmd.exe on Windows).
func TestAConversationIsFoundThroughALauncher(t *testing.T) {
	child, parent := liveProcesses(t)
	if pp, ok := hook.ParentPID(child); !ok || pp != parent {
		t.Skip("this platform cannot read a parent pid")
	}
	s := hookStore(t)
	writeHook(t, s, hook.Entry{SessionID: idA, PID: child})
	list := FromSessions([]session.Info{{ID: "s1", Panes: []session.PaneInfo{{ID: "p1", Pid: parent, Command: []string{"claude"}, Dir: "/a"}}}})
	if len(list) != 1 || list[0].SessionID != idA {
		t.Fatalf("roster = %+v", list)
	}
}

// A roster written before SessionID, PID and Started existed must still load,
// and come back exactly as it did then.
func TestAnOldRosterFileStillLoads(t *testing.T) {
	rdir := t.TempDir()
	t.Setenv(DirEnv, rdir)
	// The fixture is the unsuffixed file; under $HV_INSTANCE the reader would
	// look for roster-lost-<instance>.json instead.
	t.Setenv(daemon.InstanceEnv, "")
	dir := filepath.Join(t.TempDir(), "api")
	claudeConversations(t, dir, idA)
	old := `{
  "saved": "2026-12-01T10:00:00Z",
  "agents": [
    {"name": "api", "dir": ` + jsonQuote(dir) + `, "command": ["claude", "--dangerously-skip-permissions"]}
  ]
}`
	if err := os.WriteFile(filepath.Join(rdir, "roster-lost.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	lost := Lost()
	want := []Entry{{Name: "api", Dir: dir, Command: []string{"claude", "--dangerously-skip-permissions"}}}
	if !reflect.DeepEqual(lost, want) {
		t.Fatalf("Lost = %+v, want %+v", lost, want)
	}
	if got := ResumeCommand(lost[0]); !reflect.DeepEqual(got, []string{"claude", "--dangerously-skip-permissions", "--continue"}) {
		t.Fatalf("an old entry comes back as %v", got)
	}
	f := &fakeStarter{}
	start := time.Now()
	if _, err := Bring(context.Background(), lost[0], f); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("an entry with no process was waited for")
	}
}

func TestTheNewFieldsSurviveARestart(t *testing.T) {
	t.Setenv(DirEnv, t.TempDir())
	want := []Entry{{Name: "api", Dir: "/src/api", Command: []string{"claude"}, SessionID: idA, PID: 42, Started: 7}}
	if err := Save(want); err != nil {
		t.Fatal(err)
	}
	if _, err := Rotate(); err != nil {
		t.Fatal(err)
	}
	if got := Lost(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Lost = %+v, want %+v", got, want)
	}
}

func stubProcessStart(t *testing.T, f func(int) (int64, bool)) {
	t.Helper()
	prev := processStart
	processStart = f
	t.Cleanup(func() { processStart = prev })
}

func TestBringWaitsForTheOldProcessFirst(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "api")
	claudeConversations(t, dir, idA)
	gone := time.Now().Add(200 * time.Millisecond)
	var startedWhileAlive bool
	stubProcessStart(t, func(pid int) (int64, bool) {
		if pid == 4242 && time.Now().Before(gone) {
			return 99, true
		}
		return 0, false
	})
	f := &recordingStarter{onStart: func() {
		if time.Now().Before(gone) {
			startedWhileAlive = true
		}
	}}
	got, err := Bring(context.Background(), Entry{Name: "api", Dir: dir, Command: []string{"claude"}, SessionID: idA, PID: 4242, Started: 99}, f)
	if err != nil {
		t.Fatal(err)
	}
	if startedWhileAlive {
		t.Fatal("the new agent was started while the old process was still running")
	}
	if !reflect.DeepEqual(got, []string{"claude", "--resume", idA}) {
		t.Fatalf("Bring = %v", got)
	}
}

func TestBringDoesNotWaitForAnUnrelatedProcess(t *testing.T) {
	prev := ExitWait
	ExitWait = 5 * time.Second
	t.Cleanup(func() { ExitWait = prev })
	// Same pid, another start time: the number was reused.
	stubProcessStart(t, func(int) (int64, bool) { return 100, true })
	start := time.Now()
	if _, err := Bring(context.Background(), Entry{Name: "x", Dir: "/a", Command: []string{"bash"}, PID: 7, Started: 99}, &fakeStarter{}); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("waited for a process that only shares the pid")
	}
}

func TestBringGivesUpWaitingAfterExitWait(t *testing.T) {
	prev := ExitWait
	ExitWait = 150 * time.Millisecond
	t.Cleanup(func() { ExitWait = prev })
	stubProcessStart(t, func(int) (int64, bool) { return 99, true })
	f := &fakeStarter{}
	start := time.Now()
	if _, err := Bring(context.Background(), Entry{Name: "x", Dir: "/a", Command: []string{"bash"}, PID: 7, Started: 99}, f); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < ExitWait || d > 3*time.Second {
		t.Fatalf("waited %v, want about %v", d, ExitWait)
	}
	if len(f.started) != 1 {
		t.Fatalf("started %v", f.started)
	}
}

type recordingStarter struct {
	fakeStarter
	onStart func()
}

func (r *recordingStarter) Start(ctx context.Context, cmd []string) error {
	r.onStart()
	return r.fakeStarter.Start(ctx, cmd)
}

func jsonQuote(s string) string {
	b := []byte{'"'}
	for _, r := range s {
		if r == '"' || r == '\\' {
			b = append(b, '\\')
		}
		b = append(b, string(r)...)
	}
	return string(append(b, '"'))
}

func daemonList(pid int) []daemon.SessionInfo {
	return []daemon.SessionInfo{{ID: "s1", Name: "api", CWD: "/a", Panes: []daemon.PaneInfo{{ID: "p1", PID: pid, Command: []string{"claude"}}}}}
}
