package ui

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/fleet"
)

// Choosing the agent a new pane runs.
//
// `n` then enter is still the whole happy path: the default agent, one key.
// When more than one agent is installed, tab in the new-agent box cycles
// through them, and the box says which one will start. Only agents whose
// program is on PATH (or that the user defined in the config file) are
// offered: offering one that cannot start would be a picker of failures.

// agentPick is the new-agent box's choice. Zero value: the default agent.
type agentPick struct {
	choices []config.Choice
	idx     int
}

// lookPath is exec.LookPath, a variable so a test can install fake agents.
var lookPath = exec.LookPath

// resetAgentPick is called as the box opens: re-read what is installed, and
// start on the default.
func (m *model) resetAgentPick() {
	if !m.ownsPanes() {
		m.pick = agentPick{}
		return
	}
	c := m.effectiveConfig()
	m.pick = agentPick{choices: c.Choices(lookPath)}
}

// handleAgentPickKey takes tab and shift+tab in the new-agent box. It reports
// whether it used the key.
func (m *model) handleAgentPickKey(key string) bool {
	switch key {
	case "tab":
		m.cycleAgent(1)
	case "shift+tab":
		m.cycleAgent(-1)
	default:
		return false
	}
	return true
}

// cycleAgent moves the choice on by one (tab) or back (shift+tab).
func (m *model) cycleAgent(step int) {
	n := len(m.pick.choices)
	if n < 2 {
		return
	}
	m.pick.idx = ((m.pick.idx+step)%n + n) % n
}

// pickedCommand is the command the box will start: the chosen agent's, or the
// default pane command when nothing was chosen.
func (m *model) pickedCommand() []string {
	if m.pick.idx > 0 && m.pick.idx < len(m.pick.choices) {
		return append([]string(nil), m.pick.choices[m.pick.idx].Command...)
	}
	return append([]string(nil), defaultPaneCommand...)
}

// pickedLabel names the chosen agent for the prompt line.
func (m *model) pickedLabel() string {
	if m.pick.idx > 0 && m.pick.idx < len(m.pick.choices) {
		return m.pick.choices[m.pick.idx].Name
	}
	if len(m.pick.choices) > 0 {
		return m.pick.choices[0].Name
	}
	return strings.Join(defaultPaneCommand, " ")
}

// pickHint is the tail of the prompt label: how to choose another agent, when
// there is another to choose.
func (m *model) pickHint() string {
	if len(m.pick.choices) < 2 {
		return ""
	}
	return fmt.Sprintf(" (tab: %d/%d)", m.pick.idx+1, len(m.pick.choices))
}

// effectiveConfig is the config the Console starts agents with: the file, with
// the command the process was started with (HV_COMMAND) taking the default
// agent's place.
func (m *model) effectiveConfig() config.Config {
	c := m.cfg
	if len(m.baseCommand) > 0 {
		// baseCommand was computed with skip_permissions as it stood at
		// startup; take that back off so the switch can be turned off.
		c.Command = config.StripSkipPermissions(m.baseCommand)
		c.Agent = ""
	}
	return c
}

// agentLabel is the short agent name a row carries: "codex", "gemini". Empty
// for a row whose agent nobody identified.
func agentLabel(s fleet.Session) string { return agents.Label(s.Harness) }

// withAgentLabel appends a row's agent to its name, inside the name column's
// width, so the other columns do not move.
func withAgentLabel(name string, s fleet.Session, width int) string {
	label := agentLabel(s)
	if label == "" || width < 16 {
		return truncate(name, width)
	}
	tag := " · " + label
	room := width - displayWidth(tag)
	// The name is the row's identity; the agent is a detail. Only carry the
	// tag when the whole name still fits beside it: "pt-alp… · claude" on a
	// 120-column screen left two agents in one project indistinguishable.
	if room < displayWidth(name) {
		return truncate(name, width)
	}
	return truncate(name, room) + tag
}
