package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Fuzz targets for discovery (issue #73): what other programs print about
// agents (`claude agents --json`, `tmux list-panes`), what the kernel hands back
// about processes (/proc/<pid>/stat, kern.procargs2, whose argv the process
// itself chose), and what an agent draws on its screen.
//
// Run one locally with, for example:
//
//	go test -run='^$' -fuzz='^FuzzParseClaudeAgents$' -fuzztime=60s ./internal/fleet

func validFleetState(s State) bool {
	switch s {
	case StateWorking, StateIdle, StateNeedsInput, StateLimitReached, StateDone, StateUnknown:
		return true
	}
	return false
}

// FuzzParseClaudeAgents feeds arbitrary bytes to the `claude agents --json`
// parser. Properties: every session it returns has an ID, a known state and a
// reason (invariant 5); an interactive session is keyed by a positive pid and
// is never attachable; a background one is keyed by its daemon id; and every
// entry of a well-formed array is either returned or reported (invariant 3:
// a broken entry never costs the others).
func FuzzParseClaudeAgents(f *testing.F) {
	if raw, err := os.ReadFile(filepath.Join("testdata", "claude_agents.json")); err == nil {
		f.Add(raw)
	}
	f.Add([]byte(`[{"id":"bg1","pid":10,"kind":"background","status":"busy","startedAt":1764000000000}]`))
	f.Add([]byte(`noise before [{"pid":42,"cwd":"/x","status":"waiting","waitingFor":"permission"}] noise after`))
	f.Add([]byte(`[{"pid":-1},{"id":""},{"kind":"background"},{"pid":7,"state":"done"},{"pid":8,"status":"novel"}]`))
	f.Add([]byte(`[{"pid":1e99}]`))
	f.Add([]byte(`][`))
	f.Fuzz(func(t *testing.T, out []byte) {
		sessions, err := parseClaudeAgents(out)
		for _, s := range sessions {
			if s.ID == "" || !validFleetState(s.State) || s.StateReason == "" {
				t.Fatalf("session %+v lacks an id, a known state or a reason", s)
			}
			switch s.Kind {
			case KindInteractive:
				if s.PID <= 0 || s.ID != "pid:"+strconv.Itoa(s.PID) || s.Attachable {
					t.Fatalf("interactive session %+v", s)
				}
			case KindBackground:
				if !s.Attachable || strings.HasPrefix(s.ID, "pid:") {
					t.Fatalf("background session %+v", s)
				}
			default:
				t.Fatalf("session kind %q", s.Kind)
			}
		}
		arr, ok := trimToJSONArray(out)
		if !ok {
			return
		}
		var entries []json.RawMessage
		if json.Unmarshal(arr, &entries) != nil {
			return
		}
		reported := 0
		if err != nil {
			if j, ok := err.(interface{ Unwrap() []error }); ok {
				reported = len(j.Unwrap())
			} else {
				reported = 1
			}
		}
		if len(sessions)+reported != len(entries) {
			t.Fatalf("%d entries became %d sessions and %d errors", len(entries), len(sessions), reported)
		}
	})
}

// FuzzParseTmuxPanes checks the tmux list-panes reader: every pane it keeps has
// a positive pid and a non-empty, trimmed target.
func FuzzParseTmuxPanes(f *testing.F) {
	f.Add([]byte("1234 main:0.1\n5678 work:2.0\n"))
	f.Add([]byte("  \nabc def\n-1 x\n99\n0 y\n"))
	f.Add([]byte("12 \t target with spaces \r\n"))
	f.Fuzz(func(t *testing.T, out []byte) {
		panes, _ := parseTmuxPanes(out)
		for _, p := range panes {
			if p.pid <= 0 || p.target == "" || strings.TrimSpace(p.target) != p.target {
				t.Fatalf("pane %+v", p)
			}
		}
	})
}

// FuzzParsePIDID checks the process-keyed id reader: a success is a positive
// pid, and formatting that pid back gives an id that parses to the same pid.
func FuzzParsePIDID(f *testing.F) {
	for _, s := range []string{"pid:1234", "pid:1234@lq2x9k0", " pid:7 ", "pid:", "pid:-3", "pid:0@x", "pid:99999999999999999999", "bg1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, id string) {
		pid, q, ok := ParsePIDID(id)
		if !ok {
			if pid != 0 || q != "" {
				t.Fatalf("ParsePIDID(%q) failed but returned %d %q", id, pid, q)
			}
			return
		}
		if pid <= 0 {
			t.Fatalf("ParsePIDID(%q) = %d", id, pid)
		}
		if again, _, ok := ParsePIDID(PIDID(pid)); !ok || again != pid {
			t.Fatalf("PIDID(%d) = %q does not parse back", pid, PIDID(pid))
		}
	})
}

// FuzzParseProcArgs2 feeds arbitrary bytes to the macOS argv decoder. The
// buffer comes from the kernel but its contents are the process's own argv
// and environment, so a process chooses them. Properties: no panic, no argv
// entry is empty or contains a NUL, the exe has no NUL, and argv never has
// more entries than the buffer has NUL-separated fields.
func FuzzParseProcArgs2(f *testing.F) {
	f.Add(procargs2(3, "/usr/local/bin/node", 3, "node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js", "--resume", "HOME=/x"))
	f.Add(procargs2(1, "/bin/sh", 0, "sh"))
	f.Add(procargs2(-5, "x", 0))
	f.Add(procargs2(2147483647, "big", 0, "a"))
	f.Add([]byte{1, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		exe, argv, ok := parseProcArgs2(b)
		if strings.IndexByte(exe, 0) >= 0 {
			t.Fatalf("exe %q contains NUL", exe)
		}
		for _, a := range argv {
			if a == "" || strings.IndexByte(a, 0) >= 0 {
				t.Fatalf("argv entry %q", a)
			}
		}
		if ok != (exe != "" || len(argv) > 0) {
			t.Fatalf("ok = %v with exe %q argv %q", ok, exe, argv)
		}
		if len(argv) > bytes.Count(b, []byte{0})+1 {
			t.Fatalf("%d argv entries from %d NULs", len(argv), bytes.Count(b, []byte{0}))
		}
	})
}

// FuzzReadStat feeds arbitrary /proc/<pid>/stat contents to the reader. The
// comm field in it is the process's own name, which it sets. Properties: no
// panic, and a success came from a line with a ")" followed by at least 20
// fields.
func FuzzReadStat(f *testing.F) {
	f.Add([]byte("1234 (claude) S 1 1234 1234 0 -1 4194560 100 0 0 0 5 3 0 0 20 0 8 0 98765 1000 100 18446744073709551615\n"))
	f.Add([]byte("7 (a) b) (c) R 6 7 7 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 x 0 0\n"))
	f.Add([]byte("1 (x)"))
	f.Add([]byte(")"))
	f.Fuzz(func(t *testing.T, b []byte) {
		path := filepath.Join(t.TempDir(), "stat")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, ok := readStat(path)
		if !ok {
			return
		}
		s := string(b)
		i := strings.LastIndexByte(s, ')')
		if i < 0 || len(strings.Fields(s[i+1:])) < 20 {
			t.Fatalf("readStat accepted %q", b)
		}
	})
}

// FuzzMaskMentionMenu checks the @-mention mask: it returns the same number of
// lines, only ever blanks a line (never edits one), blanks only the
// "+ "/"* " menu rows, and leaves every other harness's screen untouched.
func FuzzMaskMentionMenu(f *testing.F) {
	if data, err := os.ReadFile(filepath.Join("testdata", "screens", "claude-code-2.1.325-at-menu.txt")); err == nil {
		if _, body, ok := strings.Cut(string(data), "\n---\n"); ok {
			f.Add(true, body)
		}
	}
	rule := strings.Repeat("─", 20)
	f.Add(true, "    + a.md\n    * agent (agent) – does things…\n"+rule+"\n❯ @te\n"+rule+"\n  footer")
	f.Add(true, "* Thinking… (3s)\n\n"+rule+"\n❯ \n"+rule)
	f.Add(false, "    + a.md\n"+rule+"\n❯ @x\n"+rule)
	f.Fuzz(func(t *testing.T, claude bool, screen string) {
		id := "codex"
		if claude {
			id = "claude-code"
		}
		tail := strings.Split(screen, "\n")
		orig := append([]string(nil), tail...)
		out := MaskMentionMenu(id, tail)
		for i := range tail {
			if tail[i] != orig[i] {
				t.Fatal("MaskMentionMenu modified its input")
			}
		}
		if len(out) != len(tail) {
			t.Fatalf("%d lines in, %d out", len(tail), len(out))
		}
		for i := range out {
			if out[i] == tail[i] {
				continue
			}
			if !claude {
				t.Fatalf("line %d changed for harness %s", i, id)
			}
			if out[i] != "" || !mentionRow.MatchString(tail[i]) {
				t.Fatalf("line %d %q became %q; only menu rows may be blanked", i, tail[i], out[i])
			}
		}
	})
}

// FuzzScreenRules reads an arbitrary screen with every bundled harness, the
// way the Inbox does for a pane hv owns. Properties: the state is one hv
// knows, the reason is mandatory and names who decided (the bundled rules or
// hv's supplement), and the same screen always reads the same way.
func FuzzScreenRules(f *testing.F) {
	src, err := NewHarnessSource()
	if err != nil {
		f.Fatalf("loading bundled manifests: %v", err)
	}
	ids := src.Registry.IDs()
	if len(ids) == 0 {
		f.Fatal("no bundled harnesses")
	}
	index := map[string]int{}
	for i, id := range ids {
		index[id] = i
	}
	files, _ := filepath.Glob(filepath.Join("testdata", "screens", "*.txt"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			f.Fatal(err)
		}
		head, body, ok := strings.Cut(string(data), "\n---\n")
		if !ok {
			continue
		}
		which := 0
		for _, line := range strings.Split(head, "\n") {
			if v, ok := strings.CutPrefix(line, "# harness: "); ok {
				which = index[strings.TrimSpace(v)]
			}
		}
		f.Add(uint8(which), body)
	}
	f.Fuzz(func(t *testing.T, which uint8, screen string) {
		id := ids[int(which)%len(ids)]
		tail := strings.Split(screen, "\n")
		src.Screen = func(context.Context, Session) ([]string, bool) { return tail, true }
		s1 := src.SessionAs(context.Background(), id, "fuzz", Proc{PID: 1})
		if !validFleetState(s1.State) || s1.StateReason == "" {
			t.Fatalf("%s read the screen as %q (%q)", id, s1.State, s1.StateReason)
		}
		if !strings.HasPrefix(s1.StateReason, "harness ") && !strings.HasPrefix(s1.StateReason, "hv supplement: ") {
			t.Fatalf("reason does not say who decided: %q", s1.StateReason)
		}
		s2 := src.SessionAs(context.Background(), id, "fuzz", Proc{PID: 1})
		if s2.State != s1.State || s2.StateReason != s1.StateReason {
			t.Fatalf("the same screen read twice: %s (%s) then %s (%s)", s1.State, s1.StateReason, s2.State, s2.StateReason)
		}
	})
}
