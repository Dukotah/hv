package roster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Dukotah/hv/internal/hook"
	"github.com/Dukotah/hv/internal/session"
)

// claudeSessionFiles makes Claude Code's <config>/sessions directory, with a
// pid file for each process in files (its pid, conversation and procStart),
// and returns the directory.
func claudeSessionFiles(t *testing.T, files ...claudeSessionFile) string {
	t.Helper()
	cfg := os.Getenv("CLAUDE_CONFIG_DIR")
	if cfg == "" {
		t.Fatal("CLAUDE_CONFIG_DIR is not set")
	}
	dir := filepath.Join(cfg, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		raw, _ := json.Marshal(map[string]any{
			"pid": f.PID, "sessionId": f.SessionID, "procStart": f.ProcStart,
			"cwd": "/somewhere", "kind": "interactive", "status": "idle",
		})
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(f.PID)+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func startOf(t *testing.T, pid int) string {
	t.Helper()
	ticks, ok := hook.ProcessStart(pid)
	if !ok {
		t.Skip("this platform cannot read a process start time")
	}
	return strconv.FormatInt(ticks, 10)
}

// TestPidFileNamesThePanesConversation is #106: with no hooks installed,
// Claude Code's own <pid>.json says which conversation the process in a pane
// is in, and hv uses it once the file's start time proves it is that process.
func TestPidFileNamesThePanesConversation(t *testing.T) {
	self, parent := liveProcesses(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	claudeSessionFiles(t, claudeSessionFile{PID: self, SessionID: idA, ProcStart: startOf(t, self)})

	got := claudeSessionFileIDs(map[int]string{self: hook.HarnessClaudeCode})
	if got[self] != idA {
		t.Fatalf("own pid file: %v, want %s", got, idA)
	}
	// A launcher pane (claude.cmd → node) is the agent's parent: the pid
	// file's process joins it by the same walk a hook report's does.
	got = claudeSessionFileIDs(map[int]string{parent: hook.HarnessClaudeCode})
	if got[parent] != idA {
		t.Fatalf("launcher pane: %v, want %s", got, idA)
	}
	// Another agent's pane is never given a Claude conversation.
	if got := claudeSessionFileIDs(map[int]string{self: "codex"}); len(got) != 0 {
		t.Fatalf("codex pane: %v, want nothing", got)
	}
}

// TestPidFileFromAnotherProcessIsNotUsed: a file whose procStart is not the
// live process's start time was left by a process that is gone, whose pid now
// names something else. So is one for a pid that is not running at all.
func TestPidFileFromAnotherProcessIsNotUsed(t *testing.T) {
	self, _ := liveProcesses(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	start := startOf(t, self)
	ticks, _ := strconv.ParseInt(start, 10, 64)
	claudeSessionFiles(t, claudeSessionFile{PID: self, SessionID: idA, ProcStart: strconv.FormatInt(ticks-1, 10)})
	if got := claudeSessionFileIDs(map[int]string{self: hook.HarnessClaudeCode}); len(got) != 0 {
		t.Fatalf("stale pid file: %v, want nothing", got)
	}

	// No procStart at all (an older Claude Code): nothing to prove it by.
	claudeSessionFiles(t, claudeSessionFile{PID: self, SessionID: idA})
	if got := claudeSessionFileIDs(map[int]string{self: hook.HarnessClaudeCode}); len(got) != 0 {
		t.Fatalf("pid file without procStart: %v, want nothing", got)
	}

	// A file named for one pid that describes another, or an id that is not
	// one, is not read.
	dir := claudeSessionFiles(t)
	raw, _ := json.Marshal(map[string]any{"pid": self + 1, "sessionId": idA, "procStart": start})
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(self)+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := claudeSessionFileIDs(map[int]string{self: hook.HarnessClaudeCode}); len(got) != 0 {
		t.Fatalf("mismatched pid: %v, want nothing", got)
	}
	claudeSessionFiles(t, claudeSessionFile{PID: self, SessionID: "../../etc", ProcStart: start})
	if got := claudeSessionFileIDs(map[int]string{self: hook.HarnessClaudeCode}); len(got) != 0 {
		t.Fatalf("odd id: %v, want nothing", got)
	}
}

// TestPidFilesThatDisagreeLeaveThePaneUnknown: two live Claude Code
// processes under one pane, in different conversations, cannot be told
// apart, so the pane gets neither.
func TestPidFilesThatDisagreeLeaveThePaneUnknown(t *testing.T) {
	self, parent := liveProcesses(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	claudeSessionFiles(t,
		claudeSessionFile{PID: self, SessionID: idA, ProcStart: startOf(t, self)},
		claudeSessionFile{PID: parent, SessionID: idB, ProcStart: startOf(t, parent)},
	)
	if got := claudeSessionFileIDs(map[int]string{parent: hook.HarnessClaudeCode}); len(got) != 0 {
		t.Fatalf("two conversations under one pane: %v, want nothing", got)
	}
	// Each pane on its own process still gets its own.
	got := claudeSessionFileIDs(map[int]string{self: hook.HarnessClaudeCode})
	if got[self] != idA {
		t.Fatalf("pane on its own process: %v, want %s", got, idA)
	}
}

// TestRosterTakesThePidFileOverNothing: FromSessions records the pid file's
// conversation for a Claude pane with no hook report.
func TestRosterTakesThePidFileOverNothing(t *testing.T) {
	self, _ := liveProcesses(t)
	hookStore(t) // empty: no hooks installed
	dir := t.TempDir()
	claudeConversations(t, dir, idA)
	claudeSessionFiles(t, claudeSessionFile{PID: self, SessionID: idA, ProcStart: startOf(t, self)})
	out := FromSessions([]session.Info{{ID: "s1", Panes: []session.PaneInfo{{ID: "p1", Pid: self, Command: []string{"claude"}, Dir: dir}}}})
	if len(out) != 1 || out[0].SessionID != idA {
		t.Fatalf("roster: %+v, want session id %s", out, idA)
	}
}
