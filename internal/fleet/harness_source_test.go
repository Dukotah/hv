package fleet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testHarnessSource(t *testing.T, procs []Proc, screen ScreenFunc) *HarnessSource {
	t.Helper()
	src, err := NewHarnessSource()
	if err != nil {
		t.Fatalf("loading bundled manifests: %v", err)
	}
	src.Procs = func(context.Context) ([]Proc, error) { return procs, nil }
	src.Screen = screen
	return src
}

var claudeProc = Proc{
	PID:     922,
	Comm:    "claude",
	Argv:    []string{"claude", "--model", "opus"},
	Exe:     "/usr/local/bin/claude",
	CWD:     "/home/dev/projects/crm",
	Started: time.UnixMilli(1796070528970),
}

func TestHarnessSourceIdentifies(t *testing.T) {
	procs := []Proc{
		claudeProc,
		{PID: 5, Comm: "bash", Argv: []string{"-bash"}, Exe: "/usr/bin/bash"},
		{PID: 6, Comm: "go", Argv: []string{"go", "test", "./..."}, Exe: "/usr/local/go/bin/go"},
	}
	src := testHarnessSource(t, procs, nil)
	got, err := src.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d sessions, want only the agent: %+v", len(got), got)
	}
	s := got[0]
	if s.Harness != "claude-code" {
		t.Errorf("Harness = %q, want claude-code", s.Harness)
	}
	if s.ID != "pid:922" || s.PID != 922 || s.CWD != claudeProc.CWD {
		t.Errorf("session mapped wrong: %+v", s)
	}
	if !s.StartedAt.Equal(claudeProc.Started) {
		t.Errorf("StartedAt = %v", s.StartedAt)
	}
	// This source reads the process table, which cannot say how a session is
	// hosted. Leaving these zero is what lets Merge keep the daemon's answer.
	if s.Kind != "" || s.Attachable {
		t.Errorf("harness source must not guess hosting: %+v", s)
	}
	if s.State != StateUnknown {
		t.Errorf("State = %q, want unknown with no screen", s.State)
	}
	if !strings.Contains(s.StateReason, "no pane") || !strings.Contains(s.StateReason, "claude-code") {
		t.Errorf("StateReason must explain the Phase 1 limit: %q", s.StateReason)
	}
	if src.Name() != "harness" {
		t.Errorf("Name() = %q", src.Name())
	}
}

func TestHarnessSourceClassifiesWithAScreen(t *testing.T) {
	tests := []struct {
		name       string
		screen     []string
		want       State
		wantInText []string
	}{{
		name: "an approval prompt is needs_input and names what is on screen",
		screen: []string{
			"Bash(go test ./...)",
			"Do you want to proceed?",
			"❯ 1. Yes",
			"  2. Yes, and don't ask again for similar commands",
			"  3. No, and tell Claude what to do differently (esc)",
		},
		want:       StateNeedsInput,
		wantInText: []string{"claude-code", "needs_input", "Do you want to proceed?"},
	}, {
		name:       "a screen no rule matches stays unknown and says why",
		screen:     []string{"$ ls", "README.md"},
		want:       StateUnknown,
		wantInText: []string{"no rule matched"},
	}, {
		name:       "an unreadable screen falls back to the no-screen reason",
		screen:     nil,
		want:       StateUnknown,
		wantInText: []string{"no pane"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := testHarnessSource(t, []Proc{claudeProc}, func(context.Context, Session) ([]string, bool) {
				return tt.screen, tt.screen != nil
			})
			got, err := src.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 {
				t.Fatalf("got %+v", got)
			}
			if got[0].State != tt.want {
				t.Errorf("State = %q, want %q (reason %q)", got[0].State, tt.want, got[0].StateReason)
			}
			for _, want := range tt.wantInText {
				if !strings.Contains(got[0].StateReason, want) {
					t.Errorf("StateReason %q should carry %q", got[0].StateReason, want)
				}
			}
		})
	}
}

// TestHarnessSourceScreenSeesTheSession proves the ScreenFunc is handed the
// session it is being asked about, which is what lets a Phase 2 pane-owning
// source look the pane up by ID or PID.
func TestHarnessSourceScreenSeesTheSession(t *testing.T) {
	var saw Session
	src := testHarnessSource(t, []Proc{claudeProc}, func(_ context.Context, s Session) ([]string, bool) {
		saw = s
		return nil, false
	})
	if _, err := src.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if saw.ID != "pid:922" || saw.PID != 922 || saw.Harness != "claude-code" {
		t.Fatalf("ScreenFunc got %+v", saw)
	}
}

func TestMapHarnessState(t *testing.T) {
	tests := []struct {
		in   string
		want State
	}{
		{"working", StateWorking},
		{"idle", StateIdle},
		{"needs_input", StateNeedsInput},
		{"limit_reached", StateLimitReached},
		{"done", StateDone},
		{"", StateUnknown},
		{"meditating", StateUnknown},
	}
	for _, tt := range tests {
		if got := mapHarnessState(tt.in); got != tt.want {
			t.Errorf("mapHarnessState(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestHarnessSourceReturnsPartialOnProcError(t *testing.T) {
	boom := errors.New("proc table unreadable")
	src := testHarnessSource(t, nil, nil)
	src.Procs = func(context.Context) ([]Proc, error) { return []Proc{claudeProc}, boom }
	got, err := src.Scan(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("a partial proc scan must still yield its sessions: %+v", got)
	}
}

func TestHarnessSourceHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := testHarnessSource(t, []Proc{claudeProc}, nil)
	_, err := src.Scan(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestHarnessSourceWithoutRegistry(t *testing.T) {
	src := &HarnessSource{}
	if _, err := src.Scan(context.Background()); err == nil {
		t.Fatal("a source with no registry must say so")
	}
}

// TestListProcsLive reads the real process table. It must find this test binary
// and must not error on a machine where some /proc entries are unreadable.
func TestListProcsLive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process enumeration needs /proc; on Windows fleet degrades to the claude+hook sources, which fleet.NewHarnessSource reports as a warning")
	}
	procs, err := listProcs(context.Background())
	if err != nil {
		t.Fatalf("listProcs: %v", err)
	}
	if len(procs) == 0 {
		t.Fatal("listProcs found no processes")
	}
	var self Proc
	for _, p := range procs {
		if p.PID == 1 || strings.Contains(p.Comm, "test") {
			self = p
		}
	}
	if self.PID == 0 {
		t.Skip("no recognisable process to assert on")
	}
	if self.Comm == "" && len(self.Argv) == 0 {
		t.Errorf("process %d has neither comm nor argv: %+v", self.PID, self)
	}
}

func TestReadStatHandlesCommWithSpacesAndParens(t *testing.T) {
	dir := t.TempDir()
	old := procRoot
	procRoot = dir
	t.Cleanup(func() { procRoot = old })

	fields := make([]string, 0, 30)
	fields = append(fields, "4793", "(weird (name) here)", "S", "4700")
	for i := 4; i < 22; i++ {
		fields = append(fields, "0")
	}
	fields[21] = "12345" // starttime is the 22nd field overall
	writeProcFile(t, dir, "4793/stat", strings.Join(fields, " ")+"\n")

	ppid, ticks, ok := readStat(filepath.Join(dir, "4793", "stat"))
	if !ok {
		t.Fatal("readStat refused a valid stat line")
	}
	if ppid != 4700 {
		t.Errorf("ppid = %d, want 4700", ppid)
	}
	if ticks != 12345 {
		t.Errorf("starttime = %d, want 12345", ticks)
	}
}

func TestReadProcFromFakeProcfs(t *testing.T) {
	dir := t.TempDir()
	old := procRoot
	procRoot = dir
	t.Cleanup(func() { procRoot = old })

	writeProcFile(t, dir, "77/comm", "claude\n")
	writeProcFile(t, dir, "77/cmdline", "claude\x00--model\x00opus\x00")
	fields := []string{"77", "(claude)", "S", "70"}
	for i := 4; i < 22; i++ {
		fields = append(fields, "0")
	}
	fields[21] = "900"
	writeProcFile(t, dir, "77/stat", strings.Join(fields, " ")+"\n")

	boot := time.Unix(1700000000, 0)
	p, ok := readProc(77, boot)
	if !ok {
		t.Fatal("readProc refused a readable process")
	}
	if p.Comm != "claude" || len(p.Argv) != 3 || p.Argv[2] != "opus" || p.PPID != 70 {
		t.Fatalf("got %+v", p)
	}
	if want := boot.Add(9 * time.Second); !p.Started.Equal(want) {
		t.Errorf("Started = %v, want %v", p.Started, want)
	}
}

func TestReadProcSkipsEmptyProcess(t *testing.T) {
	dir := t.TempDir()
	old := procRoot
	procRoot = dir
	t.Cleanup(func() { procRoot = old })
	writeProcFile(t, dir, "88/stat", "88 (x) S 1\n")
	if _, ok := readProc(88, time.Time{}); ok {
		t.Fatal("a process with neither comm nor argv has nothing to identify on")
	}
}

func writeProcFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestHarnessSourceNamesTheDetectionRule: a wrong identification has to be
// traceable to one manifest predicate, the same way a wrong state does, so the
// reason carries the rule as the manifest spells it.
func TestHarnessSourceNamesTheDetectionRule(t *testing.T) {
	src := testHarnessSource(t, []Proc{claudeProc}, nil)
	got, err := src.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	if !strings.Contains(got[0].StateReason, "identified by") {
		t.Errorf("StateReason must name the detection rule: %q", got[0].StateReason)
	}
	// The rule is the library's own wording, not ours: it must be findable in
	// the manifest by searching for the string we printed.
	if !strings.Contains(got[0].StateReason, "=") {
		t.Errorf("the rule should read as a manifest predicate (comm=claude): %q", got[0].StateReason)
	}
}

// TestHarnessSourceIgnoresWrapperProcesses is the over-match guard the harness
// library's own DetectReport doc warns about: a shell whose ARGV merely
// mentions an agent is not an agent. Verified against the real launcher script
// shape on this machine (bash /home/dev/claude-launch.sh), which must not turn
// into a session.
func TestHarnessSourceIgnoresWrapperProcesses(t *testing.T) {
	procs := []Proc{
		{PID: 816, Comm: "bash", Argv: []string{"bash", "/home/dev/claude-launch.sh"}, Exe: "/usr/bin/bash"},
		{PID: 817, Comm: "grep", Argv: []string{"grep", "claude"}, Exe: "/usr/bin/grep"},
		{PID: 818, Comm: "tail", Argv: []string{"tail", "-f", "/tmp/claude.log"}, Exe: "/usr/bin/tail"},
		claudeProc,
	}
	src := testHarnessSource(t, procs, nil)
	got, err := src.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].PID != claudeProc.PID {
		t.Fatalf("only the agent itself is a session, got %d: %+v", len(got), got)
	}
}

func TestHarnessSourceIgnoresPackageInstallProcesses(t *testing.T) {
	for _, tc := range []struct {
		name string
		proc Proc
		want string
	}{
		{
			name: "npm installs Codex using a process title",
			proc: Proc{Comm: "npm install @op", Argv: []string{"npm install @openai/codex"}, Exe: "/usr/bin/node"},
		},
		{
			name: "npm installs Copilot using a process title",
			proc: Proc{Comm: "npm install @gi", Argv: []string{"npm install @github/copilot"}, Exe: "/usr/bin/node"},
		},
		{
			name: "npm uses separate arguments",
			proc: Proc{Comm: "npm", Argv: []string{"npm", "install", "@openai/codex"}, Exe: "/usr/bin/node"},
		},
		{
			name: "npm uses its JavaScript entry point",
			proc: Proc{
				Comm: "node", Exe: `C:\Program Files\nodejs\node.exe`,
				Argv: []string{`C:\Program Files\nodejs\node.exe`, `C:\Program Files\nodejs\node_modules\npm\bin\npm-cli.js`, "install", "@github/copilot"},
			},
		},
		{
			name: "standalone Codex",
			proc: Proc{Comm: "codex", Argv: []string{"codex", "install"}, Exe: "/usr/local/bin/codex"},
			want: "codex",
		},
		{
			name: "npm exec launches Codex",
			proc: Proc{Comm: "npm exec @opena", Argv: []string{"npm exec @openai/codex"}, Exe: "/usr/bin/node"},
			want: "codex",
		},
		{
			name: "Copilot installed under node_modules",
			proc: Proc{Comm: "node", Argv: []string{"node", "/node_modules/@github/copilot/index.js"}, Exe: "/usr/bin/node"},
			want: "copilot",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.proc.PID = 100
			src := testHarnessSource(t, []Proc{tc.proc}, nil)
			got, err := src.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("installer created a session: %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Harness != tc.want {
				t.Fatalf("sessions = %+v, want one %s session", got, tc.want)
			}
		})
	}
}

// The goose manifest trusts the name only at an install location, because
// pressly/goose (database migrations) is also called goose.
func TestHarnessSourceFindsGooseExe(t *testing.T) {
	for _, tc := range []struct {
		name string
		exe  string
		want string
	}{
		{"goose's PowerShell installer", `C:\Users\dev\.local\bin\goose.exe`, "goose"},
		{"upper case extension", `C:\Users\dev\.local\bin\goose.EXE`, "goose"},
		{"unix install", "/home/dev/.local/bin/goose", "goose"},
		{"the migration tool from scoop", `C:\Users\dev\scoop\apps\goose\current\goose.exe`, ""},
		{"the migration tool from go install", `C:\Users\dev\go\bin\goose.exe`, ""},
		{"unreadable path", "", ""},
		{"extension alone", ".exe", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// As the Windows scan reports it: the image path is the whole command line.
			p := Proc{PID: 100, Comm: "goose", Argv: []string{tc.exe}, Exe: tc.exe}
			got, err := testHarnessSource(t, []Proc{p}, nil).Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("sessions = %+v, want none", got)
				}
				return
			}
			if len(got) != 1 || got[0].Harness != tc.want {
				t.Fatalf("sessions = %+v, want one %s session", got, tc.want)
			}
		})
	}
}
