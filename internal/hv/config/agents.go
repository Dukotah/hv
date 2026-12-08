package config

import (
	"fmt"
	"os/exec"
	"slices"
	"sort"
	"strings"

	"github.com/Dukotah/hv/internal/hv/agents"
)

// AgentConfig defines an agent, or changes a built-in one, under a name of the
// user's choosing:
//
//	"agents": {
//	  "codex":  {"command": ["codex", "--model", "gpt-5.5"]},
//	  "review": {"command": ["claude", "--permission-mode", "plan"]},
//	  "mine":   {"command": ["my-agent"], "skip_permissions_args": ["--auto"]}
//	}
//
// The program a command runs decides which built-in agent it is, and so which
// skip-permissions flag and which continue arguments apply: "review" above is
// Claude Code. A program hv does not know runs as a plain pane.
type AgentConfig struct {
	// Command is what a pane for this agent runs. Empty keeps the built-in
	// agent's own command, which is only meaningful for a built-in name.
	Command []string `json:"command,omitempty"`
	// SkipPermissionsArgs replaces the arguments skip_permissions adds for
	// this agent. Set it for an agent hv does not know, or to choose a
	// different mode for one it does.
	SkipPermissionsArgs []string `json:"skip_permissions_args,omitempty"`
}

// AgentCommand is the command a pane for the named agent runs, with
// skip_permissions applied. An empty name is the default agent: Agent if set,
// else Command, else the built-in default.
func (c Config) AgentCommand(name string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.TrimSpace(c.Agent)
	}
	var (
		cmd []string
		def AgentConfig
	)
	switch {
	case name == "":
		cmd = slices.Clone(DefaultCommand)
		if len(c.Command) > 0 {
			cmd = slices.Clone(c.Command)
		}
	default:
		var ok bool
		def, ok = c.agentDef(name)
		if len(def.Command) > 0 {
			cmd = slices.Clone(def.Command)
		} else if a, found := agents.Lookup(name); found {
			cmd = a.LaunchCommand()
		} else if !ok {
			return nil, fmt.Errorf("config: no agent called %q (known: %s)", name, strings.Join(c.AgentNames(), ", "))
		} else {
			return nil, fmt.Errorf("config: agent %q has no command", name)
		}
	}
	if !c.SkipPermissions {
		return cmd, nil
	}
	if len(def.SkipPermissionsArgs) > 0 {
		if !containsAll(cmd[1:], def.SkipPermissionsArgs) {
			cmd = append(cmd, def.SkipPermissionsArgs...)
		}
		return cmd, nil
	}
	if a, ok := agents.ForCommand(cmd); ok {
		return a.WithSkipPermissions(cmd), nil
	}
	return cmd, nil
}

// agentDef finds a user-defined agent, case-insensitively.
func (c Config) agentDef(name string) (AgentConfig, bool) {
	if d, ok := c.Agents[name]; ok {
		return d, true
	}
	for k, d := range c.Agents {
		if strings.EqualFold(k, name) {
			return d, true
		}
	}
	return AgentConfig{}, false
}

// DefaultAgentName is the name of the agent a new pane runs, or "" when the
// default command is not one hv knows.
func (c Config) DefaultAgentName() string {
	if n := strings.TrimSpace(c.Agent); n != "" {
		if _, ok := c.agentDef(n); ok {
			return n
		}
		if a, ok := agents.Lookup(n); ok {
			return a.Name
		}
		return n
	}
	cmd := DefaultCommand
	if len(c.Command) > 0 {
		cmd = c.Command
	}
	if a, ok := agents.ForCommand(cmd); ok {
		return a.Name
	}
	return ""
}

// AgentNames lists every agent name the config can start: the user's own,
// then the built-ins.
func (c Config) AgentNames() []string {
	var out []string
	for k := range c.Agents {
		out = append(out, k)
	}
	sort.Strings(out)
	for _, a := range agents.All() {
		if !slices.ContainsFunc(out, func(s string) bool { return strings.EqualFold(s, a.Name) }) {
			out = append(out, a.Name)
		}
	}
	return out
}

// Choice is one agent a new pane could run.
type Choice struct {
	Name    string
	Command []string
}

// Choices are the agents worth offering for a new pane: the default first,
// then each user-defined agent, then each built-in agent whose program is on
// PATH. Nothing that cannot start is offered. lookPath nil is exec.LookPath.
func (c Config) Choices(lookPath func(string) (string, error)) []Choice {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	var out []Choice
	seen := map[string]bool{}
	add := func(name string) {
		key := strings.ToLower(name)
		if seen[key] {
			return
		}
		cmd, err := c.AgentCommand(name)
		if err != nil || len(cmd) == 0 {
			return
		}
		if name != "" {
			// The default is always offered (it is what `n` has always
			// started); anything else must be startable.
			if _, err := lookPath(cmd[0]); err != nil {
				return
			}
		}
		seen[key] = true
		label := name
		if label == "" {
			label = c.DefaultAgentName()
			if label == "" {
				label = agents.ExeBase(cmd[0])
			}
			seen[strings.ToLower(label)] = true
		}
		out = append(out, Choice{Name: label, Command: cmd})
	}
	add("")
	names := make([]string, 0, len(c.Agents))
	for k := range c.Agents {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		add(k)
	}
	for _, a := range agents.Installed(lookPath) {
		add(a.Name)
	}
	return out
}

// StripSkipPermissions undoes what skip_permissions added to a command, so a
// command computed with the switch on can be recomputed with it off.
func StripSkipPermissions(cmd []string) []string {
	if a, ok := agents.ForCommand(cmd); ok {
		return a.StripSkipPermissions(cmd)
	}
	return slices.Clone(cmd)
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}
