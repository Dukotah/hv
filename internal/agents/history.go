package agents

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

// The History checks. Asking an agent to continue a conversation it does not
// have is an error for some agents, and the pane would open already dead, so
// where hv can see an agent's saved conversations it looks before asking.

var notAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// ClaudeProjectKey is the directory name Claude Code keeps a folder's
// conversations under: the path with every non-alphanumeric character turned
// into a dash.
func ClaudeProjectKey(dir string) string { return notAlnum.ReplaceAllString(dir, "-") }

// ClaudeResumeTarget identifies the conversation a planned Claude command
// would reopen. A folder alone is not enough: it may have several sessions.
func ClaudeResumeTarget(cmd []string, dir string) string {
	a, ok := ForCommand(cmd)
	if !ok || a.Name != "claude" {
		return ""
	}
	for i := 1; i < len(cmd); i++ {
		switch arg := cmd[i]; {
		case arg == "--":
			return ""
		case arg == "--resume" || arg == "-r":
			if i+1 < len(cmd) && plausibleSessionID(cmd[i+1]) {
				return cmd[i+1]
			}
			return ""
		case strings.HasPrefix(arg, "--resume="):
			return strings.TrimPrefix(arg, "--resume=")
		case arg == "--continue" || arg == "-c":
			return latestClaudeConversation(dir)
		}
	}
	return ""
}

// Prefer no match over guessing when modification times tie.
func latestClaudeConversation(dir string) string {
	root, ok := claudeRoot()
	if !ok || dir == "" {
		return ""
	}
	entries, err := os.ReadDir(filepath.Join(root, "projects", ClaudeProjectKey(dir)))
	if err != nil {
		return ""
	}
	var newest os.FileInfo
	id := ""
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return ""
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if newest == nil || info.ModTime().After(newest.ModTime()) {
			newest, id = info, name
		} else if info.ModTime().Equal(newest.ModTime()) {
			id = ""
		}
	}
	return id
}

// claudeHistory: Claude Code keeps conversations under
// <config>/projects/<ClaudeProjectKey(dir)>/*.jsonl.
func claudeHistory(dir string) (bool, bool) {
	if dir == "" {
		return false, true
	}
	root, ok := claudeRoot()
	if !ok {
		return false, false
	}
	hits, _ := filepath.Glob(filepath.Join(root, "projects", ClaudeProjectKey(dir), "*.jsonl"))
	return len(hits) > 0, true
}

// claudeSessionHistory: one conversation is
// <config>/projects/<ClaudeProjectKey(dir)>/<id>.jsonl. A conversation that
// was never written to (an agent nobody typed into) has no file, and
// `claude --resume <id>` refuses it.
func claudeSessionHistory(dir, id string) (bool, bool) {
	if dir == "" || id == "" {
		return false, true
	}
	root, ok := claudeRoot()
	if !ok {
		return false, false
	}
	st, err := os.Stat(filepath.Join(root, "projects", ClaudeProjectKey(dir), id+".jsonl"))
	return err == nil && st.Mode().IsRegular(), true
}

// ClaudeTranscript is the file Claude Code records conversation id in, and
// whether there is one. dir is where the agent works now, which is only a
// hint: the file stays under the folder the conversation began in.
func ClaudeTranscript(dir, id string) (string, bool) {
	root, ok := claudeRoot()
	if !ok || !plausibleSessionID(id) {
		return "", false
	}
	path := filepath.Join(root, "projects", ClaudeProjectKey(dir), id+".jsonl")
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
		return path, true
	}
	hits, _ := filepath.Glob(filepath.Join(root, "projects", "*", id+".jsonl"))
	if len(hits) != 1 {
		return "", false
	}
	return hits[0], true
}

// claudeRoot is Claude Code's config directory: CLAUDE_CONFIG_DIR, else
// ~/.claude.
func claudeRoot() (string, bool) {
	if root := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); root != "" {
		return root, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	return filepath.Join(home, ".claude"), true
}

// codexScanLimit bounds how many rollouts codexHistory opens: the newest ones,
// which is where a folder somebody just restarted an agent in will be.
const codexScanLimit = 300

// codexHistory: Codex writes each session to
// $CODEX_HOME/sessions/YYYY/MM/DD/rollout-<time>-<id>.jsonl (~/.codex without
// CODEX_HOME), whose first record is session_meta naming the cwd. This is the
// layout the harness manifest's [transcript] block reads.
func codexHistory(dir string) (bool, bool) {
	if dir == "" {
		return false, true
	}
	root := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, false
		}
		root = filepath.Join(home, ".codex")
	}
	files, _ := filepath.Glob(filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl"))
	// The path sorts by date, then by the time in the name: newest last.
	sort.Strings(files)
	want := cleanDir(dir)
	for i, n := len(files)-1, 0; i >= 0 && n < codexScanLimit; i, n = i-1, n+1 {
		if cwd, ok := codexCWD(files[i]); ok && cleanDir(cwd) == want {
			return true, true
		}
	}
	return false, true
}

// codexCWD reads the cwd out of a rollout's first record. The record's shape
// has moved between releases (a top-level cwd, or one inside payload), so both
// are looked at.
func codexCWD(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	if !sc.Scan() {
		return "", false
	}
	var rec struct {
		CWD     string `json:"cwd"`
		Payload struct {
			CWD string `json:"cwd"`
		} `json:"payload"`
	}
	if json.Unmarshal(sc.Bytes(), &rec) != nil {
		return "", false
	}
	if rec.Payload.CWD != "" {
		return rec.Payload.CWD, true
	}
	return rec.CWD, rec.CWD != ""
}

func cleanDir(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// aiderHistory: Aider appends the chat to .aider.chat.history.md in the folder
// it runs in, and --restore-chat-history reads it back.
func aiderHistory(dir string) (bool, bool) {
	if dir == "" {
		return false, true
	}
	st, err := os.Stat(filepath.Join(dir, ".aider.chat.history.md"))
	return err == nil && st.Size() > 0, true
}

// ClaudeRoot is Claude Code's config directory (CLAUDE_CONFIG_DIR, else
// ~/.claude), and false when there is no home directory to find it in.
func ClaudeRoot() (string, bool) { return claudeRoot() }
