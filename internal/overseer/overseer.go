// Package overseer is the agent that manages the other agents, and the limits
// on what it may do without asking.
//
// The overseer is an ordinary Claude Code chat in an hv pane whose only tools
// are hv's own (`hv mcp`): it has no shell and no file tools, so everything it
// can do to another agent goes through one place. That place is [Decide]. It is
// asked twice, by code and never by the model: a PreToolUse hook answers
// allow, ask or deny before each call, and the MCP server refuses a denied
// call again. The prompt tells the model its limits only so that it does not
// waste turns; nothing depends on the model keeping to them.
package overseer

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Dukotah/hv/internal/atomicio"
)

// Mode is how much the overseer may do on its own.
type Mode string

const (
	// Watch sees everything and touches nothing.
	Watch Mode = "watch"
	// Cautious asks before every action.
	Cautious Mode = "cautious"
	// Semi hands out work freely, and asks before it stops an agent or
	// answers a prompt an agent is blocked on.
	Semi Mode = "semi"
	// Auto does all of it unasked.
	Auto Mode = "auto"

	Default = Semi
)

// Modes is every mode, most careful first.
var Modes = []Mode{Watch, Cautious, Semi, Auto}

// Describe says what a mode allows, in one line.
func (m Mode) Describe() string {
	switch m {
	case Watch:
		return "watches and reports; never acts"
	case Cautious:
		return "asks you before every action"
	case Semi:
		return "gives tasks and starts agents; asks before stopping one or answering its menus"
	case Auto:
		return "does all of that unasked, stopping agents and answering their menus included"
	}
	return ""
}

// Parse reads a mode's name. Empty is the default.
func Parse(s string) (Mode, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return Default, nil
	}
	for _, m := range Modes {
		if s == string(m) {
			return m, nil
		}
	}
	return Watch, fmt.Errorf("unknown overseer mode %q (want watch, cautious, semi or auto)", s)
}

// Next is the mode after m, for a switch that cycles.
func (m Mode) Next() Mode {
	for i, x := range Modes {
		if x == m {
			return Modes[(i+1)%len(Modes)]
		}
	}
	return Watch
}

// Decision is what happens to one tool call. The values are the ones a Claude
// Code PreToolUse hook answers with.
type Decision string

const (
	Allow Decision = "allow"
	Ask   Decision = "ask"
	Deny  Decision = "deny"
)

// ToolPrefix is how Claude Code names the tools of the MCP server [Command]
// registers.
const ToolPrefix = "mcp__hv__"

// Decide says whether the overseer may call tool with args in mode m, and why.
// tool is hv's own name for it. A tool this does not know is treated as the
// most serious kind, and asked about even in Auto.
func Decide(m Mode, tool string, args json.RawMessage) (Decision, string) {
	serious := false
	switch tool {
	case "list_agents", "list_chats", "agent_status", "peek_agent", "wait_for_agent", "list_worktrees", "list_queued":
		return Allow, "it only looks"
	case "start_agent", "cancel_queued", "stop_recording":
	case "send_to_agent":
		// force is what answers a permission prompt or types into an agent
		// that is not at rest, and option answers a menu by label (a
		// folder-trust dialog among them). Arguments that cannot be read
		// count as force.
		var a struct {
			Force  bool   `json:"force"`
			Option string `json:"option"`
		}
		serious = json.Unmarshal(args, &a) != nil || a.Force || a.Option != ""
	case "stop_agent", "remove_worktree", "start_recording":
		// Removing a worktree can lose work, like stopping an agent; and only
		// one the overseer made is ever allowed (cmd/hv overseerMayTouch).
		// Recording writes everything an agent prints, secrets included, to
		// a file: never unasked, so it needs the user's OK below Auto.
		serious = true
	default:
		if m == Watch {
			return Deny, "overseer mode is watch"
		}
		return Ask, "hv does not know this tool"
	}
	switch m {
	case Auto:
		return Allow, "overseer mode is auto"
	case Semi:
		if serious {
			return Ask, "overseer mode is semi: stopping an agent, answering its menu, or recording it needs your OK"
		}
		return Allow, "overseer mode is semi"
	case Cautious:
		return Ask, "overseer mode is cautious: every action needs your OK"
	}
	return Deny, "overseer mode is watch: it may look but not act (change it with `hv overseer mode`, or , in the Console)"
}

// settingsFile marks an overseer's command line: it is how hv knows one again
// after a restart or a restore, whatever its session is called.
const settingsFile = "hv-overseer-settings.json"

//go:embed prompt.md
var prompt string

// Command writes the overseer's files into dir and returns the command that
// runs it. hv is the hv executable its hook and tools call. env is added to
// both.
func Command(dir, hv, model string, env map[string]string) ([]string, error) {
	settings := map[string]any{"env": env, "hooks": map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": "*",
		"hooks":   []any{map[string]any{"type": "command", "command": hv, "args": []string{"overseer-gate"}, "timeout": 10}},
	}}}}
	servers := map[string]any{"mcpServers": map[string]any{"hv": map[string]any{
		"command": hv, "args": []string{"mcp", "-overseer"}, "env": env,
	}}}
	sp, mp, pp := filepath.Join(dir, settingsFile), filepath.Join(dir, "hv-overseer-mcp.json"), filepath.Join(dir, "hv-overseer-prompt.md")
	for path, v := range map[string]any{sp: settings, mp: servers} {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := atomicio.WriteFile(path, b, 0o600); err != nil {
			return nil, err
		}
	}
	if err := atomicio.WriteFile(pp, []byte(prompt), 0o600); err != nil {
		return nil, err
	}
	cmd := []string{
		"claude", "--name", "overseer",
		"--settings", sp, "--mcp-config", mp, "--append-system-prompt-file", pp,
		// Only hv's tools, hv's settings and hv's prompts-on rule: the user's
		// own allow-lists and skip-permissions must not widen a mode.
		"--strict-mcp-config", "--setting-sources=", "--tools=", "--permission-mode", "manual",
	}
	if model != "" {
		cmd = append(cmd, "--model", model)
	}
	return cmd, nil
}

// Is reports whether cmd runs an overseer.
func Is(cmd []string) bool {
	for _, a := range cmd {
		if strings.HasSuffix(a, settingsFile) {
			return true
		}
	}
	return false
}
