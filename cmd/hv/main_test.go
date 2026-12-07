package main

import "testing"

// The bug this guards against was live for one commit and, during testing, wrote
// hv's hooks into the real ~/.claude/settings.json: Go's flag package stops parsing
// at the first positional, so `hooks status -path /tmp/x` silently ignored -path and
// fell back to the user's own settings file. An ignored flag whose fallback edits the
// user's live harness config is a safety bug, not a usability one.
func TestSplitHooksArgsHonoursPathAfterSubcommand(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantSub  string
		wantRest []string
	}{
		{"subcommand then flag — the regression", []string{"status", "-path", "/tmp/x"}, "status", []string{"-path", "/tmp/x"}},
		{"flag then subcommand", []string{"-path", "/tmp/x", "status"}, "", []string{"-path", "/tmp/x", "status"}},
		{"subcommand alone", []string{"install"}, "install", []string{}},
		{"nothing", nil, "", nil},
		{"flag with equals", []string{"diff", "-path=/tmp/x"}, "diff", []string{"-path=/tmp/x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub, rest := splitHooksArgs(tc.args)
			if sub != tc.wantSub {
				t.Errorf("sub = %q, want %q", sub, tc.wantSub)
			}
			if len(rest) != len(tc.wantRest) {
				t.Fatalf("rest = %v, want %v", rest, tc.wantRest)
			}
			for i := range rest {
				if rest[i] != tc.wantRest[i] {
					t.Errorf("rest[%d] = %q, want %q", i, rest[i], tc.wantRest[i])
				}
			}
		})
	}
}

// An explicit -path must ALWAYS win. If this ever returns the home path when given
// one, hv edits a file the user did not name.
func TestResolveSettingsPathPrefersTheFlag(t *testing.T) {
	got, err := resolveSettingsPath("/tmp/explicit/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	if got != "/tmp/explicit/settings.json" {
		t.Errorf("got %q, want the explicit path", got)
	}
}

// And with no flag it must resolve under the user's home, never the working directory.
func TestResolveSettingsPathDefaultsUnderHome(t *testing.T) {
	got, err := resolveSettingsPath("")
	if err != nil {
		t.Skipf("no home directory in this environment: %v", err)
	}
	if got == "" || got == "settings.json" {
		t.Errorf("got %q, want an absolute path under $HOME", got)
	}
}
