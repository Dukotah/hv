package fleet

import (
	"context"
	"fmt"
	"testing"
)

// The process shapes of agents that are not one native binary. Linux: the pane
// runs the npm launcher (node .../@openai/codex/bin/codex.js), which starts the
// native codex binary. Windows: the pane runs codex.cmd, so cmd.exe is the
// pane's child, node.exe under it is anonymous (no argv read), and the native
// codex.exe is what the manifests recognise.
func TestAnchorJoinsWrappedAgentsToTheirPane(t *testing.T) {
	codexNode := Proc{PID: 200, PPID: 100, Comm: "node", Argv: []string{"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}, Exe: "/usr/bin/node", CWD: "/src/api"}
	codexBin := Proc{PID: 201, PPID: 200, Comm: "codex", Argv: []string{"/usr/lib/node_modules/@openai/codex/vendor/x86_64-unknown-linux-musl/codex/codex"}, Exe: "/usr/lib/node_modules/@openai/codex/vendor/x86_64-unknown-linux-musl/codex/codex", CWD: "/src/api"}
	gemini := Proc{PID: 301, PPID: 300, Comm: "node", Argv: []string{"node", "/usr/lib/node_modules/@google/gemini-cli/dist/index.js"}, Exe: "/usr/bin/node", CWD: "/src/web"}
	shell := Proc{PID: 300, PPID: 1, Comm: "bash", Argv: []string{"bash"}, Exe: "/bin/bash"}
	stray := Proc{PID: 401, PPID: 400, Comm: "codex", Argv: []string{"codex"}, Exe: "/usr/local/bin/codex"}

	winCodex := Proc{PID: 502, PPID: 501, Comm: "codex", Argv: []string{`C:\Users\me\AppData\Roaming\npm\node_modules\@openai\codex\vendor\x86_64-pc-windows-msvc\codex\codex.exe`}, Exe: `C:\Users\me\AppData\Roaming\npm\node_modules\@openai\codex\vendor\x86_64-pc-windows-msvc\codex\codex.exe`}
	winNode := Proc{PID: 501, PPID: 500, Comm: "node", Argv: []string{`C:\Program Files\nodejs\node.exe`}, Exe: `C:\Program Files\nodejs\node.exe`}

	for _, c := range []struct {
		name    string
		procs   []Proc
		roots   map[int]bool
		parents map[int]int
		want    map[int]string // pid → harness
	}{
		{
			name:  "linux npm codex in a pane is one row, under the pane's pid",
			procs: []Proc{codexNode, codexBin},
			roots: map[int]bool{200: true},
			want:  map[int]string{200: "codex"},
		},
		{
			name:  "linux npm codex outside hv is still one row",
			procs: []Proc{codexNode, codexBin},
			want:  map[int]string{200: "codex"},
		},
		{
			name:  "an agent started from a pane's shell is joined to the pane",
			procs: []Proc{shell, gemini},
			roots: map[int]bool{300: true},
			want:  map[int]string{300: "gemini-cli"},
		},
		{
			name:    "windows codex.cmd: the walk reaches cmd.exe through the full tree",
			procs:   []Proc{winNode, winCodex},
			roots:   map[int]bool{500: true},
			parents: map[int]int{500: 10, 501: 500, 502: 501},
			want:    map[int]string{500: "codex"},
		},
		{
			name:  "an agent hv does not own keeps its own pid",
			procs: []Proc{codexNode, codexBin, stray},
			roots: map[int]bool{200: true},
			want:  map[int]string{200: "codex", 401: "codex"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := testHarnessSource(t, c.procs, nil)
			if c.roots != nil {
				src.Roots = func(context.Context) map[int]bool { return c.roots }
			}
			src.Parents = func(context.Context) (map[int]int, error) { return c.parents, nil }
			got, err := src.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			have := map[int]string{}
			for _, s := range got {
				if _, dup := have[s.PID]; dup {
					t.Fatalf("pid %d reported twice: %+v", s.PID, got)
				}
				have[s.PID] = s.Harness
				if s.ID != pidID(s.PID) {
					t.Fatalf("ID %q does not follow the pid %d", s.ID, s.PID)
				}
			}
			if len(have) != len(c.want) {
				t.Fatalf("got %v, want %v", have, c.want)
			}
			for pid, h := range c.want {
				if have[pid] != h {
					t.Fatalf("got %v, want %v", have, c.want)
				}
			}
		})
	}
}

func pidID(pid int) string { return fmt.Sprintf("pid:%d", pid) }

// The point of the join: a non-Claude agent in an hv pane gets its state from
// its own manifest's screen rules.
func TestNonClaudeAgentsInPanesGetScreenState(t *testing.T) {
	codexNode := Proc{PID: 200, PPID: 100, Comm: "node", Argv: []string{"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}, Exe: "/usr/bin/node"}
	codexBin := Proc{PID: 201, PPID: 200, Comm: "codex", Argv: []string{"codex"}, Exe: "/usr/lib/node_modules/@openai/codex/vendor/x/codex/codex"}
	gemini := Proc{PID: 301, PPID: 300, Comm: "node", Argv: []string{"node", "/usr/lib/node_modules/@google/gemini-cli/dist/index.js"}, Exe: "/usr/bin/node"}

	for _, c := range []struct {
		name   string
		procs  []Proc
		root   int
		screen []string
		want   State
	}{
		{"codex idle", []Proc{codexNode, codexBin}, 200, []string{"› Explain this codebase", "", "  ? for shortcuts                100% context left"}, StateIdle},
		{"codex working", []Proc{codexNode, codexBin}, 200, []string{"• Working (12s • esc to interrupt)", "", "› ", "  ? for shortcuts"}, StateWorking},
		{"codex wants approval", []Proc{codexNode, codexBin}, 200, []string{"Would you like to run the following command?", "$ go test ./...", "› 1. Yes, proceed (y)", "  2. No, and tell Codex what to do differently (esc)", "Press enter to confirm or esc to cancel"}, StateNeedsInput},
		{"gemini working", []Proc{gemini}, 300, []string{"⠏ Thinking about it (esc to cancel, 3s)"}, StateWorking},
	} {
		t.Run(c.name, func(t *testing.T) {
			screen := func(_ context.Context, s Session) ([]string, bool) {
				if s.PID != c.root {
					return nil, false
				}
				return c.screen, true
			}
			src := testHarnessSource(t, c.procs, screen)
			src.Roots = func(context.Context) map[int]bool { return map[int]bool{c.root: true} }
			src.Parents = func(context.Context) (map[int]int, error) { return map[int]int{300: 1, 301: 300}, nil }
			got, err := src.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].PID != c.root {
				t.Fatalf("want one session at the pane's pid %d, got %+v", c.root, got)
			}
			if got[0].State != c.want {
				t.Fatalf("State = %s (%s), want %s", got[0].State, got[0].StateReason, c.want)
			}
		})
	}
}
