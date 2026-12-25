package roster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/hook"
)

// Claude Code's own pid files, for panes without hooks (#106).
//
// Claude Code keeps <config>/sessions/<pid>.json for each interactive process
// while it runs: its pid, the conversation it is in now (sessionId, which
// follows /clear and /resume), and procStart, the process's start time in the
// same units hook.ProcessStart reads (the /proc starttime on Linux, the
// creation FILETIME on Windows). A file is used only when its procStart is the
// start time of the live process with that pid: a file left by a process that
// is gone, or whose pid now names another process, says nothing. The pid
// then joins the pane the same way a hook report's does (paneOf). A pane two
// live files claim with different conversations is left unknown: hv never
// picks between them.
//
// Where the platform cannot read a start time (macOS today), or Claude Code
// writes no such file (older versions), every id stays unknown and restore
// treats the pane as it did before: see RestoreBatch for what it does with
// two unknown panes in one folder.

// claudePidSessionIDs is the pid-file lookup, a variable for tests.
var claudePidSessionIDs = claudeSessionFileIDs

// claudeSessionFile is the part of <config>/sessions/<pid>.json hv reads.
type claudeSessionFile struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	ProcStart string `json:"procStart"`
}

// claudeSessionFileIDs maps each wanted pane pid whose agent is Claude Code
// to the conversation the Claude Code process in it says it is in.
func claudeSessionFileIDs(want map[int]string) map[int]string {
	out := map[int]string{}
	root, ok := agents.ClaudeRoot()
	if !ok {
		return out
	}
	dir := filepath.Join(root, "sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	conflict := map[int]bool{}
	for _, de := range entries {
		base, ok := strings.CutSuffix(de.Name(), ".json")
		if !ok || !de.Type().IsRegular() {
			continue
		}
		pid, err := strconv.Atoi(base)
		if err != nil || pid <= 1 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, de.Name()))
		if err != nil || len(raw) > 1<<20 {
			continue
		}
		var f claudeSessionFile
		if json.Unmarshal(raw, &f) != nil || f.PID != pid || !plausibleID(f.SessionID) {
			continue
		}
		started, err := strconv.ParseInt(strings.TrimSpace(f.ProcStart), 10, 64)
		if err != nil || started <= 0 {
			continue
		}
		if now, ok := processStart(pid); !ok || now != started {
			continue
		}
		pane, ok := paneOf(pid, want)
		if !ok || want[pane] != hook.HarnessClaudeCode {
			continue
		}
		switch prev, seen := out[pane]; {
		case conflict[pane]:
		case seen && prev != f.SessionID:
			conflict[pane] = true
			delete(out, pane)
		default:
			out[pane] = f.SessionID
		}
	}
	return out
}

// plausibleID accepts what a conversation id looks like and nothing that
// could be read as a flag or carry a path.
func plausibleID(id string) bool {
	if id == "" || len(id) > 128 || id[0] == '-' {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
