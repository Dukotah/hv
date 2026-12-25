package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// -update rewrites testdata/help and docs/CLI.md from the code:
//
//	go test ./cmd/hv -run 'TestHelpGolden|TestCLIReference' -update
var update = flag.Bool("update", false, "rewrite the golden help files and docs/CLI.md")

// captureCLI runs fn with cliOut and cliErr going to buffers.
func captureCLI(t *testing.T, fn func() int) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	oldOut, oldErr := cliOut, cliErr
	cliOut, cliErr = &out, &errb
	defer func() { cliOut, cliErr = oldOut, oldErr }()
	code = fn()
	return code, out.String(), errb.String()
}

// TestEveryCommandHasHelp holds each entry in commands.go to what help and
// the reference need, and checks that each command's -h really shows its help
// (which is how its flags are read), so a new command that parses its flags
// some other way fails here rather than in the docs.
func TestEveryCommandHasHelp(t *testing.T) {
	seen := map[*command]bool{}
	var check func(list []*command)
	check = func(list []*command) {
		words := map[string]string{}
		for _, c := range list {
			for _, w := range append([]string{c.word()}, c.Aliases...) {
				if other, dup := words[w]; dup {
					t.Errorf("%q names both %q and %q", w, other, c.Name)
				}
				words[w] = c.Name
			}
			check(c.Subs)
		}
	}
	check(commands)
	walk(commands, func(c *command) {
		seen[c] = true
		if c.Summary == "" {
			t.Errorf("%s: no Summary", c.path())
		}
		if strings.HasSuffix(c.Summary, ".") || c.Summary != strings.TrimSpace(c.Summary) ||
			strings.ToLower(c.Summary[:1]) != c.Summary[:1] {
			t.Errorf("%s: Summary %q: write a short phrase in lower case with no full stop", c.path(), c.Summary)
		}
		if c.Run == nil && len(c.Subs) == 0 {
			t.Errorf("%s: neither Run nor Subs", c.path())
		}
		for _, e := range c.Exit {
			if e.Code == exitOK || e.Means == "" {
				t.Errorf("%s: exit %d %q: list only the failure codes, each with its meaning", c.path(), e.Code, e.Means)
			}
		}
		fs, err := commandFlags(c)
		if err != nil {
			t.Error(err)
			return
		}
		if fs == nil {
			return
		}
		fs.VisitAll(func(f *flag.Flag) {
			if strings.TrimSpace(f.Usage) == "" {
				t.Errorf("%s: flag -%s has no usage text", c.path(), f.Name)
			}
		})
	})
	if len(seen) < 30 {
		t.Errorf("only %d commands: is the table being read?", len(seen))
	}
}

// TestFlagSetsComeFromNewFlagSet keeps every subcommand's flags on a set that
// newFlagSet made, which is what gives it hv's help and errors. agent-hook is
// the one exception: Claude Code runs it, and it must print nothing, ever.
func TestFlagSetsComeFromNewFlagSet(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := strings.Count(string(src), "flag.NewFlagSet(")
		allowed := 0
		switch f {
		case "help.go": // newFlagSet itself
			allowed = 1
		case "main.go": // runAgentHook
			allowed = 1
		}
		if n != allowed {
			t.Errorf("%s calls flag.NewFlagSet %d times (want %d): use newFlagSet and parseFlags, parseOrExit or parseNoArgs", f, n, allowed)
		}
		if strings.Contains(string(src), "flag.Parse()") || strings.Contains(string(src), "flag.Bool(") {
			t.Errorf("%s uses the global flag set: plain hv's flags are rootFlags", f)
		}
	}
}

// goldenName is a command's file under testdata/help: the man page's name.
func goldenName(c *command) string {
	return filepath.Join("testdata", "help", manName(c)+".txt")
}

// TestHelpGolden pins every command's help text, and the `hv help` list, so
// a change to either shows in review.
func TestHelpGolden(t *testing.T) {
	for _, c := range documented() {
		t.Run(manName(c), func(t *testing.T) {
			var code int
			var out, errOut string
			if c == rootCmd {
				code, out, errOut = captureCLI(t, func() int { return runHelp(nil) })
			} else {
				code, out, errOut = captureCLI(t, func() int { return runCommand(c, []string{"-h"}) })
			}
			if code != exitOK || errOut != "" {
				t.Fatalf("exit %d, stderr %q", code, errOut)
			}
			path := goldenName(c)
			if *update {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update to write it)", err)
			}
			if got := strings.ReplaceAll(string(want), "\r\n", "\n"); out != got {
				t.Errorf("help differs from %s (run with -update if the change is meant):\n--- got\n%s\n--- want\n%s", path, out, got)
			}
		})
	}
	// No stray files: a removed command's golden file goes with it.
	files, _ := filepath.Glob(filepath.Join("testdata", "help", "*.txt"))
	want := map[string]bool{}
	for _, c := range documented() {
		want[goldenName(c)] = true
	}
	for _, f := range files {
		if !want[f] {
			if *update {
				_ = os.Remove(f)
				continue
			}
			t.Errorf("%s belongs to no command", f)
		}
	}
}

// TestHelpFormsAgree: -h, -help, --help and `hv help <command>` print the same.
func TestHelpFormsAgree(t *testing.T) {
	walk(commands, func(c *command) {
		if c.Hidden {
			return
		}
		_, want, _ := captureCLI(t, func() int { return runHelp(strings.Fields(c.Name)) })
		for _, h := range []string{"-h", "-help", "--help"} {
			code, got, errOut := captureCLI(t, func() int { return runCommand(c, []string{h}) })
			if code != exitOK || errOut != "" || got != want {
				t.Errorf("%s %s: exit %d, stderr %q; output matches `hv help %s`: %v", c.path(), h, code, errOut, c.Name, got == want)
			}
		}
	})
	_, overview, _ := captureCLI(t, func() int { return runHelp(nil) })
	for _, a := range []string{"-h", "--help", "-help"} {
		_, got, _ := captureCLI(t, func() int { return runCommand(findIn(commands, a), nil) })
		if got != overview {
			t.Errorf("hv %s does not print the `hv help` list", a)
		}
	}
	// Every visible command is in the list.
	walk(commands, func(c *command) {
		if !c.Hidden && !hiddenParent(c) && c.Run != nil && !strings.Contains(overview, "  "+c.path()+" ") {
			t.Errorf("`hv help` does not list %s", c.path())
		}
	})
}

func TestMistakesExit2WithASuggestion(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func() int
		want string
	}{
		{"unknown command", func() int { return unknownCommand("stauts") }, `unknown command "stauts" (did you mean "status"?)`},
		{"command prefix", func() int { return unknownCommand("work") }, `(did you mean "worktree"?)`},
		{"unknown flag", func() int { return runCommand(lookup("send"), []string{"-frce", "a", "b"}) }, "-frce (did you mean -force?)"},
		{"double-dash flag", func() int { return runCommand(lookup("peek"), []string{"--jsn", "a"}) }, "(did you mean -json?)"},
		{"unknown subcommand", func() int { return runCommand(lookup("worktree"), []string{"lss"}) }, `unknown command "lss" for hv worktree (did you mean "ls"?)`},
		{"group with nothing", func() int { return runCommand(lookup("worktree"), nil) }, "worktree needs a subcommand: ls, rm"},
		{"extra argument", func() int { return runCommand(lookup("ls"), []string{"extra"}) }, `ls: unexpected argument "extra"`},
		{"help for nothing", func() int { return runHelp([]string{"nope"}) }, `unknown command "nope"`},
		{"help for no sub", func() int { return runHelp([]string{"worktree", "rn"}) }, `(did you mean "rm"?)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := captureCLI(t, tc.run)
			if code != exitUsage {
				t.Errorf("exit %d, want %d", code, exitUsage)
			}
			if out != "" {
				t.Errorf("a mistake wrote to stdout: %q", out)
			}
			if !strings.Contains(errOut, tc.want) {
				t.Errorf("stderr %q does not contain %q", errOut, tc.want)
			}
		})
	}
	// Far from everything: no guess.
	_, _, errOut := captureCLI(t, func() int { return unknownCommand("xyzzy") })
	if strings.Contains(errOut, "did you mean") {
		t.Errorf("guessed for xyzzy: %q", errOut)
	}
}

func TestClosest(t *testing.T) {
	cands := []string{"status", "send", "snooze", "unsnooze", "ls", "kill", "kill-daemon"}
	for in, want := range map[string]string{
		"stauts": "status", "sned": "send", "snoze": "snooze", "l": "ls", "kil": "kill",
		"kill-deamon": "kill-daemon", "lst": "ls", "zzzzzz": "",
	} {
		if got := closest(in, cands); got != want {
			t.Errorf("closest(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestExitCodeTable checks the shared table against the constants the code
// returns, in order, so docs/CLI.md cannot drift from them.
func TestExitCodeTable(t *testing.T) {
	want := []int{exitOK, exitError, exitUsage, exitNotFound, exitRefused, exitTimeout}
	if len(exitCodes) != len(want) {
		t.Fatalf("exitCodes has %d rows, want %d", len(exitCodes), len(want))
	}
	for i, e := range exitCodes {
		if e.Code != want[i] || e.Code != i {
			t.Errorf("row %d is code %d, want %d", i, e.Code, want[i])
		}
	}
}

// TestCLIReference is the docs generator's check: docs/CLI.md is what
// `hv gen-docs` writes now. CI runs the generator and diffs as well.
func TestCLIReference(t *testing.T) {
	got, err := renderMarkdown()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "..", "docs", "CLI.md")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != strings.ReplaceAll(string(want), "\r\n", "\n") {
		t.Error("docs/CLI.md is stale: run `go run ./cmd/hv gen-docs` (or this test with -update) and commit it")
	}
	for _, c := range documented() {
		if !bytes.Contains(got, []byte("\n## "+c.path()+"\n")) {
			t.Errorf("docs/CLI.md has no section for %s", c.path())
		}
	}
}

func TestManPages(t *testing.T) {
	pages, err := renderMan("v9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range documented() {
		page, ok := pages[manName(c)+".1"]
		if !ok {
			t.Errorf("no man page for %s", c.path())
			continue
		}
		s := string(page)
		head := ".TH " + strings.ToUpper(manName(c)) + " 1 \"\" \"hv v9.9.9\""
		if !strings.Contains(s, head) {
			t.Errorf("%s: no %q", manName(c), head)
		}
		for _, sec := range []string{".SH NAME\n", ".SH SYNOPSIS\n", ".SH EXIT STATUS\n", ".SH SEE ALSO\n"} {
			if !strings.Contains(s, sec) {
				t.Errorf("%s: no %q", manName(c), sec)
			}
		}
		// A body line that starts with a dot or quote is read as a request.
		for _, l := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
			if l == "" {
				t.Errorf("%s: a blank line, which roff prints as space", manName(c))
				break
			}
			if (strings.HasPrefix(l, ".") || strings.HasPrefix(l, "'")) && !strings.HasPrefix(l, ".\\\"") && !isRoffRequest(l) {
				t.Errorf("%s: unescaped line %q", manName(c), l)
			}
		}
	}
	if len(pages) != len(documented()) {
		t.Errorf("%d pages for %d commands", len(pages), len(documented()))
	}
}

func isRoffRequest(l string) bool {
	for _, r := range []string{".TH ", ".SH ", ".PP", ".TP", ".nf", ".fi", ".RS", ".RE"} {
		if strings.HasPrefix(l, r) {
			return true
		}
	}
	return false
}

// TestGenDocsCheck runs the generator's -check against a stale and a fresh
// file.
func TestGenDocsCheck(t *testing.T) {
	dir := t.TempDir()
	md := filepath.Join(dir, "CLI.md")
	if err := os.WriteFile(md, []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := captureCLI(t, func() int { return runGenDocs([]string{"-md", md, "-check"}) }); code != exitError || !strings.Contains(errOut, "stale") {
		t.Errorf("stale file: exit %d, %q", code, errOut)
	}
	man := filepath.Join(dir, "man")
	if code, _, errOut := captureCLI(t, func() int { return runGenDocs([]string{"-md", md, "-man", man}) }); code != exitOK {
		t.Fatalf("write: exit %d, %q", code, errOut)
	}
	if code, _, errOut := captureCLI(t, func() int { return runGenDocs([]string{"-md", md, "-check"}) }); code != exitOK {
		t.Errorf("fresh file: exit %d, %q", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(man, "hv-send.1")); err != nil {
		t.Error(err)
	}
}
