package agents

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/input"
)

// Every entry must name a manifest the bundled registry really has, and that
// manifest must recognise the agent's own program. Otherwise hv would start an
// agent it then cannot see.
func TestEveryAgentIsAHarnessTheRegistryKnows(t *testing.T) {
	reg := Registry()
	if reg == nil {
		t.Fatal("no harness registry")
	}
	seen := map[string]bool{}
	for _, a := range All() {
		if seen[a.Name] {
			t.Errorf("%s listed twice", a.Name)
		}
		seen[a.Name] = true
		m := reg.Lookup(a.Harness)
		if m == nil {
			t.Errorf("%s: harness %q is not a bundled manifest", a.Name, a.Harness)
			continue
		}
		for _, exe := range a.Exe {
			// Some manifests only trust a short, generic name backed by an
			// install location (their [detect.require]); give them a real one.
			path := map[string]string{
				"amp":   "/home/u/.amp/bin/amp",
				"goose": "/home/u/.local/bin/goose",
				"qwen":  "/usr/bin/node",
			}[exe]
			id, ok := reg.Identify(exe, []string{exe}, path)
			if !ok || id != a.Harness {
				t.Errorf("%s: the registry identifies a process called %q as %q (%v), want %q", a.Name, exe, id, ok, a.Harness)
			}
		}
		if a.Display == "" || a.Source == "" || len(a.Exe) == 0 {
			t.Errorf("%s: Display, Source and Exe are required", a.Name)
		}
		if a.ContinueAfter != "" && a.ContinueSub {
			t.Errorf("%s: ContinueAfter and ContinueSub are exclusive", a.Name)
		}
	}
	for _, want := range []string{"claude", "codex", "gemini", "opencode", "aider", "cursor", "copilot", "amp", "goose", "qwen"} {
		if !seen[want] {
			t.Errorf("no entry for %s", want)
		}
	}
}

// Where a harness manifest lists the flags that turn approvals off, the flag hv
// adds must be one of them: two independent sources agreeing.
func TestSkipFlagsAgreeWithTheManifests(t *testing.T) {
	reg := Registry()
	for _, a := range All() {
		m := reg.Lookup(a.Harness)
		if m == nil || len(a.SkipPermissions) != 1 {
			continue
		}
		known := slices.Concat(m.Resume.KeepRisky, m.Resume.KeepFlags)
		if len(known) == 0 {
			continue
		}
		if !slices.Contains(known, a.SkipPermissions[0]) {
			t.Errorf("%s adds %s, which manifest %s does not list (%v)", a.Name, a.SkipPermissions[0], a.Harness, known)
		}
	}
}

func TestLookup(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"claude", "claude"}, {"Claude-Code", "claude"}, {"claude-code", "claude"},
		{"codex", "codex"}, {"gemini-cli", "gemini"}, {"gemini", "gemini"},
		{"cursor-agent", "cursor"}, {"cursor", "cursor"}, {"qwen-code", "qwen"},
		{"copilot-cli", "copilot"}, {" goose ", "goose"},
	} {
		a, ok := Lookup(c.in)
		if !ok || a.Name != c.want {
			t.Errorf("Lookup(%q) = %q, %v; want %q", c.in, a.Name, ok, c.want)
		}
	}
	if _, ok := Lookup("bash"); ok {
		t.Error("bash is not an agent")
	}
	if _, ok := Lookup(""); ok {
		t.Error("the empty name is not an agent")
	}
	// A bundled harness with no table entry is still startable, and is given
	// no skip flag hv was never told about.
	a, ok := Lookup("crush")
	if !ok || a.Harness != "crush" || len(a.Exe) == 0 || len(a.SkipPermissions) != 0 {
		t.Errorf("Lookup(crush) = %+v, %v", a, ok)
	}
}

func TestForCommandIsByProgramOnly(t *testing.T) {
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"claude"}, "claude"},
		{[]string{`C:\Users\me\AppData\Roaming\npm\codex.cmd`}, "codex"},
		{[]string{"/usr/local/bin/gemini", "--yolo"}, "gemini"},
		{[]string{`C:\bin\Claude.EXE`}, "claude"},
		{[]string{"cursor-agent"}, "cursor"},
		{[]string{"npx", "@openai/codex"}, ""},
		{[]string{"bash", "-l"}, ""},
		{nil, ""},
	} {
		a, ok := ForCommand(c.argv)
		if got := map[bool]string{true: a.Name}[ok]; got != c.want {
			t.Errorf("ForCommand(%v) = %q, want %q", c.argv, got, c.want)
		}
	}
}

func TestIdentifyLooksThroughInterpreters(t *testing.T) {
	a, ok := Identify([]string{"node", "/usr/lib/node_modules/@google/gemini-cli/dist/index.js"})
	if !ok || a.Name != "gemini" {
		t.Fatalf("Identify(node gemini) = %q, %v", a.Name, ok)
	}
	if _, ok := Identify([]string{"node", "server.js"}); ok {
		t.Fatal("a plain node script is not an agent")
	}
}

func TestWithSkipPermissions(t *testing.T) {
	for _, c := range []struct {
		in, want []string
	}{
		{[]string{"claude"}, []string{"claude", "--dangerously-skip-permissions"}},
		{[]string{"claude", "--dangerously-skip-permissions"}, []string{"claude", "--dangerously-skip-permissions"}},
		{[]string{"claude", "--permission-mode", "bypassPermissions"}, []string{"claude", "--permission-mode", "bypassPermissions"}},
		{[]string{"codex"}, []string{"codex", "--dangerously-bypass-approvals-and-sandbox"}},
		{[]string{"codex", "--yolo"}, []string{"codex", "--yolo"}},
		{[]string{"gemini"}, []string{"gemini", "--approval-mode=yolo"}},
		{[]string{"gemini", "-y"}, []string{"gemini", "-y"}},
		{[]string{"gemini", "--approval-mode", "yolo"}, []string{"gemini", "--approval-mode", "yolo"}},
		{[]string{"qwen"}, []string{"qwen", "--yolo"}},
		{[]string{"aider"}, []string{"aider", "--yes-always"}},
		{[]string{"cursor-agent"}, []string{"cursor-agent", "--force"}},
		{[]string{"copilot"}, []string{"copilot", "--allow-all"}},
		{[]string{"amp"}, []string{"amp", "--dangerously-allow-all"}},
		{[]string{"opencode"}, []string{"opencode", "--auto"}},
		// No known flag: unchanged, never Claude's.
		{[]string{"goose", "session"}, []string{"goose", "session"}},
		// After "--" nothing is a flag of ours.
		{[]string{"claude", "--", "--dangerously-skip-permissions"}, []string{"claude", "--", "--dangerously-skip-permissions", "--dangerously-skip-permissions"}},
	} {
		a, ok := ForCommand(c.in)
		if !ok {
			t.Fatalf("ForCommand(%v) found nothing", c.in)
		}
		if got := a.WithSkipPermissions(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("WithSkipPermissions(%v) = %v, want %v", c.in, got, c.want)
		}
	}
	// No agent's flag is Claude's but Claude's.
	for _, a := range All() {
		if a.Name != "claude" && slices.Contains(a.SkipPermissions, "--dangerously-skip-permissions") {
			t.Errorf("%s would get Claude's flag", a.Name)
		}
	}
}

func TestStripSkipPermissions(t *testing.T) {
	a, _ := Lookup("codex")
	got := a.StripSkipPermissions([]string{"codex", "--dangerously-bypass-approvals-and-sandbox", "-m", "o3"})
	if want := []string{"codex", "-m", "o3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestInstalledOnlyOffersWhatIsOnPath(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"codex", "gemini"} {
		fakeExe(t, dir, name)
	}
	t.Setenv("PATH", dir)
	var names []string
	for _, a := range Installed(nil) {
		names = append(names, a.Name)
	}
	if want := []string{"codex", "gemini"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("Installed = %v, want %v", names, want)
	}
}

// fakeExe writes an executable called name into dir.
func fakeExe(t *testing.T, dir, name string) {
	t.Helper()
	path := filepath.Join(dir, name)
	body := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		path += ".bat"
		body = "@exit /b 0\r\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestLabel(t *testing.T) {
	for in, want := range map[string]string{"claude-code": "claude", "gemini-cli": "gemini", "cursor-agent": "cursor", "crush": "crush", "": ""} {
		if got := Label(in); got != want {
			t.Errorf("Label(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResumeFor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	withHistory := filepath.Join(home, "src", "api")
	fresh := filepath.Join(home, "src", "new")

	// Claude: a conversation on disk for withHistory only.
	key := filepath.Join(home, "claude", "projects", ClaudeProjectKey(withHistory))
	writeFile(t, filepath.Join(key, "abc.jsonl"), "{}\n")
	// Codex: a rollout whose session_meta names withHistory.
	meta := `{"type":"session_meta","payload":{"id":"x","cwd":` + jsonString(withHistory) + `}}`
	writeFile(t, filepath.Join(home, "codex", "sessions", "2026", "12", "01", "rollout-2026-12-01T10-00-00-x.jsonl"), meta+"\n")
	// Aider: its history file.
	writeFile(t, filepath.Join(withHistory, ".aider.chat.history.md"), "# chat\n")

	skipClaude := "--dangerously-skip-permissions"
	for _, c := range []struct {
		name      string
		cmd       []string
		dir       string
		want      []string
		continues bool
		verified  bool
	}{
		{"claude continues", []string{"claude", skipClaude}, withHistory, []string{"claude", skipClaude, "--continue"}, true, true},
		{"claude with nothing to continue", []string{"claude"}, fresh, []string{"claude"}, false, false},
		{"claude already resuming", []string{"claude", "--resume", "x"}, withHistory, []string{"claude", "--resume", "x"}, false, false},
		{"codex continues, keeping only flags resume takes", []string{"codex", "--dangerously-bypass-approvals-and-sandbox", "-m", "o3", "fix the bug"}, withHistory,
			[]string{"codex", "resume", "--last", "--dangerously-bypass-approvals-and-sandbox", "-m", "o3"}, true, true},
		{"codex with nothing to continue", []string{"codex"}, fresh, []string{"codex"}, false, false},
		{"codex already resuming", []string{"codex", "resume", "--last"}, withHistory, []string{"codex", "resume", "--last"}, false, false},
		{"gemini cannot be checked", []string{"gemini", "--approval-mode=yolo"}, fresh, []string{"gemini", "--approval-mode=yolo", "--resume", "latest"}, true, false},
		{"qwen", []string{"qwen"}, fresh, []string{"qwen", "--continue"}, true, false},
		{"opencode", []string{"opencode"}, fresh, []string{"opencode", "--continue"}, true, false},
		{"copilot", []string{"copilot", "--allow-all"}, fresh, []string{"copilot", "--allow-all", "--continue"}, true, false},
		{"cursor", []string{"cursor-agent", "--force"}, fresh, []string{"cursor-agent", "resume", "--force"}, true, false},
		{"aider continues", []string{"aider"}, withHistory, []string{"aider", "--restore-chat-history"}, true, true},
		{"aider with nothing to continue", []string{"aider"}, fresh, []string{"aider"}, false, false},
		{"goose session", []string{"goose", "session"}, fresh, []string{"goose", "session", "--resume"}, true, false},
		{"goose without its subcommand", []string{"goose"}, fresh, []string{"goose"}, false, false},
		{"amp continues its last thread, keeping its skip flag", []string{"amp", "--dangerously-allow-all", "-m", "high"}, fresh,
			[]string{"amp", "threads", "continue", "--last", "--dangerously-allow-all"}, true, false},
		{"amp already continuing", []string{"amp", "threads", "continue", "T-1"}, fresh, []string{"amp", "threads", "continue", "T-1"}, false, false},
		{"amp last", []string{"amp", "last"}, fresh, []string{"amp", "last"}, false, false},
		{"a shell", []string{"bash", "-l"}, withHistory, []string{"bash", "-l"}, false, false},
		{"a wrapper is not edited", []string{"npx", "@openai/codex"}, withHistory, []string{"npx", "@openai/codex"}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := ResumeFor(c.cmd, c.dir)
			if !reflect.DeepEqual(r.Command, c.want) || r.Continues != c.continues || r.Verified != c.verified {
				t.Fatalf("ResumeFor(%v) = %+v, want %v continues=%v verified=%v", c.cmd, r, c.want, c.continues, c.verified)
			}
			if r.Continues && !r.Verified && !reflect.DeepEqual(r.Fallback, c.cmd) {
				t.Fatalf("an unchecked continue must fall back to the plain command, got %v", r.Fallback)
			}
			if r.Continues && r.Verified && r.Fallback != nil {
				t.Fatalf("a checked continue needs no fallback, got %v", r.Fallback)
			}
			// Claude's continue flag is Claude's alone.
			if !strings.Contains(c.cmd[0], "claude") && slices.Contains(r.Command, "--continue") && c.cmd[0] != "qwen" && c.cmd[0] != "opencode" && c.cmd[0] != "copilot" {
				t.Fatalf("%v was given --continue", c.cmd)
			}
		})
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func jsonString(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestResumeSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	dir := filepath.Join(home, "src", "api")
	const id = "0f8e2c1a-1b4d-43be-a22a-8fbdfed119ec"
	key := filepath.Join(home, "claude", "projects", ClaudeProjectKey(dir))
	writeFile(t, filepath.Join(key, id+".jsonl"), "{}\n")
	writeFile(t, filepath.Join(key, "other.jsonl"), "{}\n")

	skip := "--dangerously-skip-permissions"
	for _, c := range []struct {
		name     string
		cmd      []string
		id       string
		want     []string
		verified bool
	}{
		{"by id", []string{"claude", skip}, id, []string{"claude", skip, "--resume", id}, true},
		{"replaces a continue", []string{"claude", "--continue", skip}, id, []string{"claude", skip, "--resume", id}, true},
		{"replaces an older id", []string{"claude", "-r", "old-id", skip}, id, []string{"claude", skip, "--resume", id}, true},
		{"replaces --resume=", []string{"claude", "--resume=old-id"}, id, []string{"claude", "--resume", id}, true},
		{"a bare --resume keeps the next flag", []string{"claude", "--resume", skip}, id, []string{"claude", skip, "--resume", id}, true},
		// Not saved for this folder: today's plan, which continues the latest.
		{"unknown conversation", []string{"claude"}, "not-saved", []string{"claude", "--continue"}, false},
		{"no id", []string{"claude"}, "", []string{"claude", "--continue"}, false},
		{"an id that is a flag", []string{"claude"}, "--dangerously-skip-permissions", []string{"claude", "--continue"}, false},
		{"an id that is a path", []string{"claude"}, "../x", []string{"claude", "--continue"}, false},
		// Agents with no resume-by-id entry are planned exactly as before.
		{"codex is untouched", []string{"codex"}, id, ResumeFor([]string{"codex"}, dir).Command, false},
		{"gemini is untouched", []string{"gemini"}, id, ResumeFor([]string{"gemini"}, dir).Command, false},
		{"a shell", []string{"bash"}, id, []string{"bash"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := ResumeSession(c.cmd, dir, c.id)
			if !reflect.DeepEqual(r.Command, c.want) {
				t.Fatalf("ResumeSession(%v, %q) = %v, want %v", c.cmd, c.id, r.Command, c.want)
			}
			if c.verified && (!r.Verified || !r.Continues || r.Fallback != nil) {
				t.Fatalf("a saved conversation is a checked resume with no fallback: %+v", r)
			}
			if !reflect.DeepEqual(r, ResumeFor(c.cmd, dir)) && !c.verified {
				t.Fatalf("without a usable id the plan must be ResumeFor's: %+v", r)
			}
		})
	}
}

func TestResumeSessionUncheckedFallsBackWithoutTheOldResume(t *testing.T) {
	a := Agent{Exe: []string{"x"}, ResumeID: []string{"--resume"}, Resumes: []string{"--resume", "--continue"}, ResumeValue: []string{"--resume"}}
	if got := a.withoutResume([]string{"x", "--continue", "--resume", "id", "--", "--resume"}); !reflect.DeepEqual(got, []string{"x", "--", "--resume"}) {
		t.Fatalf("withoutResume = %v", got)
	}
}

func TestReservedForPane(t *testing.T) {
	for _, tc := range []struct {
		detected, command, prefix string
		want                      bool
	}{
		{"", "claude", "ctrl+b", true},
		{"", "gemini", "ctrl+s", true},
		{"", "claude", "ctrl+s", false},
		{"gemini-cli", "sh", "ctrl+s", true},
		{"codex", "claude", "ctrl+b", false},
		{"unrecognized", "gemini", "ctrl+s", false},
		{"", "sh", "ctrl+b", false},
	} {
		km, err := input.NewKeymap(tc.prefix, input.DefaultBindings())
		if err != nil {
			t.Fatal(err)
		}
		reserved := ReservedForPane(tc.detected, []string{tc.command})
		if got := len(km.Conflicts(reserved)) > 0; got != tc.want {
			t.Errorf("harness %q command %q prefix %s: conflict = %t, want %t", tc.detected, tc.command, tc.prefix, got, tc.want)
		}
	}
	for _, agent := range All() {
		if conflicts := input.MustDefaultKeymap().Conflicts(agent.ReservedKeys); len(conflicts) != 0 {
			t.Errorf("default keymap shadows %s: %v", agent.Name, conflicts)
		}
	}
}
