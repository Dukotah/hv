package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// dispatchedSubcommands reads main.go's subcommand switch and returns the
// plain words it dispatches (aliases like -v or --version aside), so the
// completion list is checked against the real dispatch and a new subcommand
// cannot be forgotten.
func dispatchedSubcommands(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	start := strings.Index(text, "switch os.Args[1] {")
	if start < 0 {
		t.Fatal("main.go has no `switch os.Args[1]` dispatch to check against")
	}
	// The switch ends at the first line holding only the closing brace.
	end := strings.Index(text[start:], "\n\t\t}\n")
	if end < 0 {
		t.Fatal("cannot find the end of the dispatch switch")
	}
	block := text[start : start+end]
	caseRe := regexp.MustCompile(`case "([^"]+)"`)
	var words []string
	for _, m := range caseRe.FindAllStringSubmatch(block, -1) {
		name := m[1]
		if strings.HasPrefix(name, "-") {
			continue // aliases: -v, --version, -h ...
		}
		if !slices.Contains(words, name) {
			words = append(words, name)
		}
	}
	if len(words) == 0 {
		t.Fatal("no subcommands found in the dispatch switch")
	}
	return words
}

// TestCompletionScriptsMatchMain checks that every subcommand main dispatches
// is completed, and appears in each generated script, so a new subcommand
// cannot be forgotten.
func TestCompletionScriptsMatchMain(t *testing.T) {
	dispatched := dispatchedSubcommands(t)
	for _, name := range dispatched {
		if !slices.Contains(completionSubcommands, name) {
			t.Errorf("subcommand %q is dispatched by main.go but missing from completionSubcommands", name)
		}
	}
	scripts := map[string]string{}
	for _, shell := range completionShells {
		script, ok := completionScript(shell)
		if !ok {
			t.Fatalf("no script for %q", shell)
		}
		scripts[shell] = script
		for _, name := range completionSubcommands {
			if !strings.Contains(script, name) {
				t.Errorf("%s script does not complete %q", shell, name)
			}
		}
		// Agent names come from `hv ls`, which never starts a daemon.
		if !strings.Contains(script, "hv ls") {
			t.Errorf("%s script does not ask `hv ls` for agent names", shell)
		}
	}
}

// TestCompletionShells checks the argument handling and that each script is
// non-empty text.
func TestCompletionShells(t *testing.T) {
	for _, shell := range completionShells {
		script, ok := completionScript(shell)
		if !ok {
			t.Errorf("%q is listed but has no script", shell)
		}
		if strings.TrimSpace(script) == "" {
			t.Errorf("%q script is empty", shell)
		}
	}
	if _, ok := completionScript("cmd"); ok {
		t.Error("an unknown shell must not get a script")
	}
}
