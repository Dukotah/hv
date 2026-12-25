package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// testInstaller is pinned so no test depends on where the test binary lives,
// and so nothing here can ever reach the real ~/.claude — every path a test
// passes comes from t.TempDir().
func testInstaller(stateDir string) Installer {
	return Installer{
		Binary: "/opt/hv/bin/hv",
		Dir:    stateDir,
		Events: []string{EventStop, EventNotification},
	}
}

// userSettings is a realistic file to survive: keys in a non-alphabetical
// order, a third-party hook on an event hv also installs, a hook on an event
// hv does not touch, and nested structure hv has no business reordering.
const userSettings = `{
  "model": "fable",
  "effortLevel": "medium",
  "hooks": {
    "Stop": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "notify-send 'claude done'"
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "/usr/local/bin/audit-bash.sh",
            "timeout": 10
          }
        ]
      }
    ]
  },
  "permissions": {
    "allow": [
      "Bash(git *)",
      "Read"
    ]
  },
  "theme": "auto"
}
`

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ourEntries returns every hv-authored entry in a settings file, by event.
func ourEntries(t *testing.T, path string) map[string][]entryJSON {
	t.Helper()
	var doc struct {
		Hooks map[string][]struct {
			Matcher *string     `json:"matcher"`
			Hooks   []entryJSON `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(read(t, path)), &doc); err != nil {
		t.Fatalf("settings file is not valid JSON: %v", err)
	}
	out := map[string][]entryJSON{}
	for ev, groups := range doc.Hooks {
		for _, g := range groups {
			for _, e := range g.Hooks {
				if strings.Contains(strings.Join(append([]string{e.Command}, e.Args...), " "), MarkerPrefix) {
					out[ev] = append(out[ev], e)
				}
			}
		}
	}
	return out
}

func TestInstallCreatesMissingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "settings.json")
	in := testInstaller("/var/cache/hv/agents")

	if installed, current, err := in.Status(path); err != nil || installed || current {
		t.Fatalf("Status before install = %v, %v, %v", installed, current, err)
	}
	if err := in.Install(path); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got := ourEntries(t, path)
	if len(got) != 2 || len(got[EventStop]) != 1 || len(got[EventNotification]) != 1 {
		t.Fatalf("installed entries = %+v", got)
	}
	e := got[EventStop][0]
	if e.Type != "command" {
		t.Errorf("type = %q, want command", e.Type)
	}
	if e.Command != "/opt/hv/bin/hv" {
		t.Errorf("command = %q", e.Command)
	}
	want := []string{HookSubcommand, MarkerFlag + "=" + Marker, StateDirFlag + "=/var/cache/hv/agents", HarnessClaudeCode, EventStop}
	if strings.Join(e.Args, " ") != strings.Join(want, " ") {
		t.Errorf("args = %v, want %v", e.Args, want)
	}
	if e.Timeout != DefaultTimeoutSec {
		t.Errorf("timeout = %d, want %d", e.Timeout, DefaultTimeoutSec)
	}
	if !e.Async {
		t.Error("async = false; a blocking hook can stall the user's agent")
	}
	// No backup for a file hv created: there was nothing to back up.
	if _, err := os.Stat(path + BackupSuffix); !os.IsNotExist(err) {
		t.Errorf("backup written for a file hv authored: %v", err)
	}

	installed, current, err := in.Status(path)
	if err != nil || !installed || !current {
		t.Fatalf("Status after install = %v, %v, %v", installed, current, err)
	}
}

func TestInstallOmitsStateDirFlagWhenUnset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	in := Installer{Binary: "hv", Events: []string{EventStop}}
	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	args := ourEntries(t, path)[EventStop][0].Args
	for _, a := range args {
		if strings.HasPrefix(a, StateDirFlag) {
			t.Fatalf("args carry a state dir that was never configured: %v", args)
		}
	}
}

func TestInstallIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, userSettings)
	in := testInstaller("/cache")

	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	first := read(t, path)
	bakFirst := read(t, path+BackupSuffix)

	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	if second := read(t, path); second != first {
		t.Errorf("second install changed the file:\n--- first ---\n%s\n--- second ---\n%s", first, second)
	}
	if bakSecond := read(t, path+BackupSuffix); bakSecond != bakFirst {
		t.Error("second install rewrote the backup; the .bak must capture only the FIRST rewrite")
	}
	got := ourEntries(t, path)
	if len(got[EventStop]) != 1 {
		t.Errorf("Stop has %d hv entries after two installs, want 1", len(got[EventStop]))
	}
}

func TestInstallUninstallIsByteIdentical(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, userSettings)
	in := testInstaller("/cache")

	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	if read(t, path) == userSettings {
		t.Fatal("install changed nothing")
	}
	if err := in.Uninstall(path); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != userSettings {
		t.Fatalf("install→uninstall is not byte-identical:\n--- want ---\n%s\n--- got ---\n%s", userSettings, got)
	}
	if _, err := os.Stat(path + BackupSuffix); !os.IsNotExist(err) {
		t.Errorf("uninstall left hv's backup behind: %v", err)
	}
}

// TestInstallKeepsUTF8BOM is #108: a settings.json that starts with a UTF-8
// byte-order mark (Windows PowerShell 5 writes one) was refused with
// "invalid character 'ï'". hv now reads past the mark, writes it back, and
// install→uninstall stays byte-identical, with or without the backup.
func TestInstallKeepsUTF8BOM(t *testing.T) {
	const orig = "\xef\xbb\xbf{\r\n  \"model\": \"sonnet\"\r\n}\r\n"
	for _, keepBak := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "settings.json")
		writeFile(t, path, orig)
		in := testInstaller("/cache")

		if err := in.Install(path); err != nil {
			t.Fatalf("Install: %v", err)
		}
		got := read(t, path)
		if !strings.HasPrefix(got, "\xef\xbb\xbf{") || strings.HasPrefix(got, "\xef\xbb\xbf\xef\xbb\xbf") {
			t.Fatalf("installed file does not start with exactly one BOM: %q", got)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(got, "\xef\xbb\xbf")), &doc); err != nil || doc["model"] != "sonnet" || doc["hooks"] == nil {
			t.Fatalf("installed file = %q (%v)", got, err)
		}
		if installed, current, err := in.Status(path); err != nil || !installed || !current {
			t.Fatalf("Status = %v, %v, %v", installed, current, err)
		}
		if err := in.Install(path); err != nil || read(t, path) != got {
			t.Fatalf("second install changed the file (%v)", err)
		}
		if !keepBak {
			if err := os.Remove(path + BackupSuffix); err != nil {
				t.Fatal(err)
			}
		}
		if err := in.Uninstall(path); err != nil {
			t.Fatalf("Uninstall: %v", err)
		}
		after := read(t, path)
		if keepBak && after != orig {
			t.Fatalf("install→uninstall is not byte-identical:\n want %q\n  got %q", orig, after)
		}
		if !strings.HasPrefix(after, "\xef\xbb\xbf{") {
			t.Fatalf("uninstall dropped the BOM: %q", after)
		}
	}
}

func TestInstallPreservesUserSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, userSettings)
	if err := testInstaller("/cache").Install(path); err != nil {
		t.Fatal(err)
	}
	got := read(t, path)

	// Every one of the user's own values survives.
	for _, want := range []string{
		`"model": "fable"`,
		`"effortLevel": "medium"`,
		`"theme": "auto"`,
		`notify-send 'claude done'`,
		`/usr/local/bin/audit-bash.sh`,
		`"matcher": "Bash"`,
		`"Bash(git *)"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("install dropped %s\n%s", want, got)
		}
	}
	// And their order. A tool that reorders your config is a tool you stop
	// trusting with your config.
	order := []string{`"model"`, `"effortLevel"`, `"hooks"`, `"permissions"`, `"theme"`}
	last := -1
	for _, k := range order {
		i := strings.Index(got, k)
		if i < 0 {
			t.Fatalf("key %s missing", k)
		}
		if i < last {
			t.Errorf("install reordered keys: %s moved before its predecessor", k)
		}
		last = i
	}
	// The third-party Stop hook is still FIRST in its event; hv appends.
	stop := strings.Index(got, "notify-send")
	ours := strings.Index(got, MarkerPrefix)
	if stop > ours {
		t.Error("hv's entry was inserted before a third-party entry")
	}
}

func TestUninstallRemovesOnlyOurs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, userSettings)
	in := testInstaller("/cache")
	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	// A different hv version's entry, in a group of its own, plus an entry
	// that merely mentions a binary called hv but is not hv's work.
	raw := read(t, path)
	raw = strings.Replace(raw, `"Stop": [`, `"Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "/usr/bin/hv",
            "args": [
              "agent-hook",
              "--marker=hv-agent-hook/v0",
              "claude-code",
              "Stop"
            ]
          },
          {
            "type": "command",
            "command": "hv-lookalike"
          }
        ]
      },`, 1)
	writeFile(t, path, raw)

	if err := in.Uninstall(path); err != nil {
		t.Fatal(err)
	}
	got := read(t, path)
	if strings.Contains(got, MarkerPrefix) {
		t.Errorf("uninstall left an hv entry (any version) behind:\n%s", got)
	}
	for _, want := range []string{"notify-send 'claude done'", "hv-lookalike", "/usr/local/bin/audit-bash.sh"} {
		if !strings.Contains(got, want) {
			t.Errorf("uninstall removed %q, which hv did not write:\n%s", want, got)
		}
	}
	// Still valid JSON, and no empty hooks array left to fail the schema.
	var doc map[string]any
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("uninstall produced invalid JSON: %v", err)
	}
	if strings.Contains(got, `"hooks": []`) {
		t.Errorf("left an empty hooks list, which the settings schema rejects:\n%s", got)
	}
}

func TestUninstallDropsEmptyGroupsAndEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	in := testInstaller("/cache")
	if err := in.Install(path); err != nil { // hv-only file
		t.Fatal(err)
	}
	if err := in.Uninstall(path); err != nil {
		t.Fatal(err)
	}
	got := read(t, path)
	var doc map[string]any
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("invalid JSON after uninstall: %v", err)
	}
	if _, ok := doc["hooks"]; ok {
		t.Errorf(`"hooks" survived with nothing in it: %s`, got)
	}
	if installed, _, err := in.Status(path); err != nil || installed {
		t.Fatalf("Status after uninstall = %v, %v", installed, err)
	}
}

func TestUninstallOnMissingOrForeignFileIsNoop(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "settings.json")
	if err := Uninstall(missing); err != nil {
		t.Fatalf("Uninstall on a missing file: %v", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("Uninstall created a file")
	}

	foreign := filepath.Join(dir, "other.json")
	writeFile(t, foreign, userSettings)
	if err := Uninstall(foreign); err != nil {
		t.Fatalf("Uninstall on a file with no hv entries: %v", err)
	}
	if got := read(t, foreign); got != userSettings {
		t.Fatalf("Uninstall rewrote a file hv never touched:\n%s", got)
	}
}

func TestRefusesUnparseableSettings(t *testing.T) {
	cases := map[string]string{
		"truncated":     `{"model": "fable"`,
		"not an object": `[1,2,3]`,
		"trailing junk": `{"a":1} garbage`,
		"empty-ish":     `   not json   `,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			writeFile(t, path, body)
			in := testInstaller("/cache")

			if err := in.Install(path); err == nil {
				t.Error("Install: want a refusal")
			}
			if got := read(t, path); got != body {
				t.Errorf("Install rewrote an unparseable file:\n%s", got)
			}
			if err := in.Uninstall(path); err == nil {
				t.Error("Uninstall: want a refusal")
			}
			if _, _, err := in.Status(path); err == nil {
				t.Error("Status: want a refusal")
			}
			if _, err := os.Stat(path + BackupSuffix); !os.IsNotExist(err) {
				t.Error("a refusal still wrote a backup")
			}
		})
	}
}

func TestRefusesWhenHooksIsNotAnObject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	body := `{"hooks": ["Stop"]}`
	writeFile(t, path, body)
	if err := testInstaller("/cache").Install(path); err == nil {
		t.Error("Install: want a refusal")
	}
	if got := read(t, path); got != body {
		t.Errorf("file was rewritten: %s", got)
	}
}

func TestRefusesWhenEventIsNotAnArray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	body := `{"hooks": {"Stop": {"matcher": ""}}}`
	writeFile(t, path, body)
	if err := testInstaller("/cache").Install(path); err == nil {
		t.Error("Install: want a refusal")
	}
	if got := read(t, path); got != body {
		t.Errorf("file was rewritten: %s", got)
	}
}

func TestBackupKeepsTheOriginalOnFirstRewriteOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, userSettings)
	in := testInstaller("/cache")
	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path+BackupSuffix); got != userSettings {
		t.Fatalf("backup is not the original file:\n%s", got)
	}
	// The user edits their settings, then hv installs again (with a different
	// state dir, so the install really does rewrite). The backup must still
	// hold the pre-hv original.
	edited := strings.Replace(read(t, path), `"theme": "auto"`, `"theme": "dark"`, 1)
	writeFile(t, path, edited)
	if err := testInstaller("/other-cache").Install(path); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path+BackupSuffix); got != userSettings {
		t.Fatalf("a later install overwrote the first backup:\n%s", got)
	}
	if !strings.Contains(read(t, path), `"theme": "dark"`) {
		t.Error("the user's later edit was lost")
	}
}

func TestInstallRewritesSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles", "claude-settings.json")
	writeFile(t, target, userSettings)
	link := filepath.Join(dir, "settings.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	in := testInstaller("/cache")
	if err := in.Install(link); err != nil {
		t.Fatalf("Install through a symlink: %v", err)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("hv replaced the symlink with a regular file")
	}
	if !strings.Contains(read(t, target), MarkerPrefix) {
		t.Error("the symlink target was not rewritten")
	}
	// The backup sits beside the TARGET, not the link.
	if _, err := os.Stat(target + BackupSuffix); err != nil {
		t.Errorf("no backup beside the target: %v", err)
	}
	if err := in.Uninstall(link); err != nil {
		t.Fatal(err)
	}
	if got := read(t, target); got != userSettings {
		t.Fatalf("uninstall through a symlink is not byte-identical:\n%s", got)
	}
}

func TestStatusNotCurrentWhenEntryDrifts(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(Installer) Installer
	}{
		{"binary moved", func(in Installer) Installer { in.Binary = "/usr/local/bin/hv"; return in }},
		{"state dir changed", func(in Installer) Installer { in.Dir = "/elsewhere"; return in }},
		{"another event wanted", func(in Installer) Installer {
			in.Events = []string{EventStop, EventNotification, EventPermissionRequest}
			return in
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			writeFile(t, path, userSettings)
			in := testInstaller("/cache")
			if err := in.Install(path); err != nil {
				t.Fatal(err)
			}
			next := tc.mutate(in)
			installed, current, err := next.Status(path)
			if err != nil {
				t.Fatal(err)
			}
			if !installed {
				t.Error("installed = false, but hv's entries are there")
			}
			if current {
				t.Error("current = true, but what is on disk is not what hv would write")
			}
			// And install heals it without stacking entries.
			if err := next.Install(path); err != nil {
				t.Fatal(err)
			}
			if _, current, err := next.Status(path); err != nil || !current {
				t.Fatalf("Status after re-install = %v, %v", current, err)
			}
			got := ourEntries(t, path)
			total := 0
			for _, es := range got {
				total += len(es)
			}
			if total != len(next.Events) {
				t.Errorf("%d hv entries after re-install, want %d", total, len(next.Events))
			}
		})
	}
}

func TestStatusSeesAnOlderVersionAsInstalledButStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, `{
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "/opt/hv/bin/hv",
            "args": [
              "agent-hook",
              "--marker=hv-agent-hook/v0",
              "claude-code",
              "Stop"
            ]
          }
        ]
      }
    ]
  }
}
`)
	in := testInstaller("/cache")
	installed, current, err := in.Status(path)
	if err != nil {
		t.Fatal(err)
	}
	if !installed || current {
		t.Fatalf("Status = %v, %v; want installed and not current", installed, current)
	}
	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	got := ourEntries(t, path)
	if len(got[EventStop]) != 1 {
		t.Fatalf("Stop has %d hv entries, want the old one replaced by exactly one", len(got[EventStop]))
	}
	if strings.Contains(read(t, path), MarkerPrefix+"0") {
		t.Error("the v0 entry survived")
	}
}

func TestInstallerDefaults(t *testing.T) {
	in := Installer{}
	if got := in.harness(); got != HarnessClaudeCode {
		t.Errorf("harness = %q", got)
	}
	if got := in.timeout(); got != DefaultTimeoutSec {
		t.Errorf("timeout = %d", got)
	}
	if len(in.events()) != len(DefaultEvents) {
		t.Errorf("events = %v", in.events())
	}
	if in.binary() == "" {
		t.Error("binary resolved to the empty string")
	}
	// The default event set must not subscribe to the per-tool-call storm.
	for _, ev := range DefaultEvents {
		if ev == EventPreToolUse || ev == EventPostToolUse {
			t.Errorf("%s is in DefaultEvents; that is one invocation per tool call", ev)
		}
	}
	// And it must cover the three transitions the Inbox rests on.
	want := map[string]bool{EventUserPromptSubmit: false, EventStop: false, EventNotification: false, EventPermissionRequest: false}
	for _, ev := range DefaultEvents {
		if _, ok := want[ev]; ok {
			want[ev] = true
		}
	}
	for ev, ok := range want {
		if !ok {
			t.Errorf("DefaultEvents is missing %s", ev)
		}
	}
}

func TestEmptyPathIsRefused(t *testing.T) {
	if err := Install(""); err == nil {
		t.Error("Install(\"\"): want an error")
	}
	if err := Uninstall("  "); err == nil {
		t.Error("Uninstall(\"  \"): want an error")
	}
	if _, _, err := Status(""); err == nil {
		t.Error("Status(\"\"): want an error")
	}
}

func TestInstalledEntryIsSchemaShaped(t *testing.T) {
	// The group wrapper Claude Code's settings schema requires:
	// {matcher?: string, hooks: [entry, ...]} with a non-empty hooks list.
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := testInstaller("/cache").Install(path); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(read(t, path)), &doc); err != nil {
		t.Fatal(err)
	}
	for ev, groups := range doc.Hooks {
		if len(groups) == 0 {
			t.Errorf("%s has an empty group list", ev)
		}
		for _, g := range groups {
			raw, ok := g["hooks"]
			if !ok {
				t.Errorf("%s group has no hooks key", ev)
				continue
			}
			var entries []entryJSON
			if err := json.Unmarshal(raw, &entries); err != nil {
				t.Errorf("%s group hooks: %v", ev, err)
				continue
			}
			if len(entries) == 0 {
				t.Errorf("%s group has an empty hooks list", ev)
			}
			// The matcher key must be PRESENT and empty ("match all").
			// Claude Code's validator documents the group as "a matcher +
			// hooks array ... or empty to match all", and PermissionRequest
			// is a tool event it says takes a matcher; an entry it refuses to
			// load disables every other hook in the user's document, so hv
			// writes the key rather than betting that it is optional.
			raw, has := g["matcher"]
			if !has {
				t.Errorf("%s group has no matcher key", ev)
				continue
			}
			var matcher string
			if err := json.Unmarshal(raw, &matcher); err != nil {
				t.Errorf("%s group matcher is not a string: %v", ev, err)
				continue
			}
			if matcher != "" {
				t.Errorf("%s group matcher = %q, want \"\" (match all)", ev, matcher)
			}
		}
	}
}

// TestPreviewIsTheDryRun covers docs/ROADMAP.md's `--dry-run`: it must show
// what Install would do and write NOTHING, and after an install it must report
// no change.
func TestPreviewIsTheDryRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, userSettings)
	in := testInstaller("/cache")

	before, after, err := in.Preview(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != userSettings {
		t.Error("Preview's current document is not the file as it stands")
	}
	if string(after) == string(before) {
		t.Error("Preview says install would change nothing, on a file with no hv entries")
	}
	if !strings.Contains(string(after), MarkerPrefix) {
		t.Error("Preview's proposed document has no hv marker")
	}
	// Nothing was written.
	if got := read(t, path); got != userSettings {
		t.Fatalf("Preview wrote to the file:\n%s", got)
	}
	if _, err := os.Lstat(path + BackupSuffix); err == nil {
		t.Error("Preview created a backup")
	}

	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	// Preview's own proposal is what install produced.
	if got := read(t, path); got != string(after) {
		t.Error("Install did not produce the document Preview proposed")
	}
	before, after, err = in.Preview(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("Preview still reports a change after a successful install")
	}
}

// TestPreviewRefusesUnparseable: a dry run on a file hv would refuse must
// refuse too, not print a proposal hv could never apply.
func TestPreviewRefusesUnparseable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, "{ not json")
	if _, _, err := testInstaller("/cache").Preview(path); err == nil {
		t.Fatal("Preview on an unparseable file: want an error")
	}
}

// TestInstallKeepsShellOperatorsVerbatim is the user-visible half of a bug
// FuzzInstallUninstall found: encoding/json HTML-escapes "&", "<" and ">", so a
// hook command like `cd web && npm test` on an event hv also installs used to
// come back from install as `cd web \u0026\u0026 npm test`, and uninstall
// could not recognise the result as the user's original.
func TestInstallKeepsShellOperatorsVerbatim(t *testing.T) {
	const orig = `{
  "hooks": {
    "Stop": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "cd web && npm test > /tmp/out.log 2>&1 < /dev/null"
          }
        ]
      }
    ]
  }
}
`
	path := filepath.Join(t.TempDir(), "settings.json")
	writeFile(t, path, orig)
	in := testInstaller("/cache")
	if err := in.Install(path); err != nil {
		t.Fatal(err)
	}
	got := read(t, path)
	if !strings.Contains(got, "cd web && npm test > /tmp/out.log 2>&1 < /dev/null") || strings.Contains(got, `\u00`) {
		t.Fatalf("install escaped the user's command:\n%s", got)
	}
	if err := in.Uninstall(path); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != orig {
		t.Fatalf("install→uninstall is not byte-identical:\n--- want ---\n%s\n--- got ---\n%s", orig, got)
	}
}
