package main

import (
	"slices"
	"strings"
	"testing"
)

// TestCompletionScriptsMatchCommands checks that every visible command in
// commands.go is completed, and that every agent command is one, so a new
// subcommand cannot be forgotten.
func TestCompletionScriptsMatchCommands(t *testing.T) {
	words := completionSubcommands()
	for _, c := range commands {
		if c.Hidden != !slices.Contains(words, c.word()) {
			t.Errorf("command %q: hidden=%v but completed=%v", c.Name, c.Hidden, !c.Hidden)
		}
	}
	for _, name := range completionAgentCommands {
		if c := lookup(name); c == nil || c.Hidden {
			t.Errorf("completionAgentCommands has %q, which is not a visible command", name)
		}
	}
	for _, shell := range completionShells {
		script, ok := completionScript(shell)
		if !ok {
			t.Fatalf("no script for %q", shell)
		}
		for _, name := range words {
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
