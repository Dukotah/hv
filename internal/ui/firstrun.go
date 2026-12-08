package ui

import (
	"strings"
	"time"
)

// firstrun.go — what an empty agent list says.
//
// The first time someone runs hv there is nothing in the list, and the screen
// used to say "no agent sessions are running" and offer ctrl+r. That is true
// and useless: a first-time user needs the two keys that put an agent on the
// screen, and to know whether they have an agent to start at all. An agent CLI
// that is not installed is the most common reason a first `n` fails, so the
// empty list checks for that before the user finds out the hard way.

// agentsOnPathEvery is how long the empty list trusts its look at PATH. Short
// enough that installing an agent in another window shows up while the user
// is looking; long enough that an idle empty Console does not search PATH on
// every frame.
const agentsOnPathEvery = 5 * time.Second

// onPath is what the empty list knows about installed agents.
type onPath struct {
	// found names the agents a new pane could start right now, the default
	// first when it is one of them.
	found []string
	// missing is the default agent's name when its program is NOT on PATH,
	// which means a plain `n` would fail.
	missing string
}

// agentsOnPath looks at PATH for the agents a new pane could start: the
// default and the user's configured agents, then the built-in ones. Cached
// for agentsOnPathEvery.
func (m *model) agentsOnPath() onPath {
	if !m.pathAt.IsZero() && time.Since(m.pathAt) < agentsOnPathEvery {
		return m.path
	}
	var p onPath
	for i, c := range m.effectiveConfig().Choices(lookPath) {
		if len(c.Command) == 0 {
			continue
		}
		if _, err := lookPath(c.Command[0]); err == nil {
			p.found = append(p.found, c.Name)
		} else if i == 0 {
			p.missing = c.Name
		}
	}
	m.path, m.pathAt = p, time.Now()
	return p
}

// firstRun is the empty list's headline and detail. panes is whether this
// Console can start an agent in a pane of its own, which is what `o` needs.
// Pure, so every case is a table test: the owner's machine always has agents
// running, so no human tester sees this screen.
func firstRun(p onPath, panes bool) (string, []string) {
	keys := "n   start an agent in this folder\n" +
		"o   open one of your projects and start one there"
	if !panes {
		keys = "n   start a background agent in this folder"
	}
	var have string
	switch {
	case len(p.found) == 0:
		have = "no agent CLI is on your PATH yet. install one, then press n:\n" +
			"  Claude Code   npm install -g @anthropic-ai/claude-code\n" +
			"  Codex CLI     npm install -g @openai/codex"
	case p.missing != "":
		have = "n starts " + p.missing + ", which is not on your PATH.\n" +
			"press tab in the n box to pick one that is: " + strings.Join(p.found, ", ")
	case len(p.found) == 1:
		have = "agent on your PATH: " + p.found[0]
	default:
		have = "agents on your PATH: " + strings.Join(p.found, ", ") +
			"\nn starts " + p.found[0] + "; tab in its box picks another."
	}
	return "no agents running yet.", []string{keys, have}
}
