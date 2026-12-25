// Package config is hv's user configuration: one small JSON file, all of it
// optional.
//
// hv works with no configuration at all — it finds projects in the places
// people keep them and runs `claude` in a new pane. The file exists for the two
// things a default cannot know: where YOUR projects live, and which agent you
// want a new pane to run.
//
//	{
//	  "project_roots": ["C:\\Users\\me\\projects", "D:\\work"],
//	  "agent": "codex",
//	  "agents": {"opus": {"command": ["claude", "--model", "opus"]}}
//	}
//
// The older "command" key still works and means the default agent's command.
//
// It lives at <user config dir>/hv/config.json — %AppData%\hv\config.json on
// Windows, ~/.config/hv/config.json on Linux — or wherever $HV_CONFIG points.
// A file that is missing is not an error. A file that is present and broken IS
// one, and is reported rather than ignored: silently falling back to defaults
// would leave a user wondering why their setting does nothing.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Dukotah/hv/internal/atomicio"
)

// Env names the variables that override the file.
const (
	// PathEnv points at the config file itself.
	PathEnv = "HV_CONFIG"
	// ProjectsEnv is a path-list of project roots, searched in addition to the
	// file's (":"-separated on Unix, ";" on Windows).
	ProjectsEnv = "HV_PROJECTS"
	// CommandEnv is the command a new pane runs, split on spaces.
	CommandEnv = "HV_COMMAND"
	// AgentEnv names the default agent, like the file's "agent".
	AgentEnv = "HV_AGENT"
)

// Config is the file's contents.
type Config struct {
	// ProjectRoots are directories whose git repositories the project picker
	// offers. A root that is itself a repository is offered too.
	ProjectRoots []string `json:"project_roots,omitempty"`
	// Command is what a new pane runs; empty means the built-in default.
	// Agent, when set, wins over it (see agents.go in this package).
	Command []string `json:"command,omitempty"`
	// Agent names the agent a new pane runs: a built-in ("claude", "codex",
	// "gemini", ...; `hv config` lists them) or a key of Agents.
	Agent string `json:"agent,omitempty"`
	// Agents defines or overrides agents by name. See AgentConfig.
	Agents map[string]AgentConfig `json:"agents,omitempty"`
	// SkipPermissions starts agents without their permission prompts, each
	// with its own flag (Claude Code --dangerously-skip-permissions, Codex
	// --dangerously-bypass-approvals-and-sandbox, ...). An agent hv knows no
	// such flag for is started unchanged. Off unless the user turns it on: it
	// is exactly as dangerous as its name.
	SkipPermissions bool `json:"skip_permissions,omitempty"`
	// NoMouse and NoBanner turn off things that are on by default.
	NoMouse  bool `json:"no_mouse,omitempty"`
	NoBanner bool `json:"no_banner,omitempty"`
	// Notify is how hv tells you an agent started waiting on you: "off",
	// "bell", "desktop" or "both". Empty means [DefaultNotify]. See
	// [Config.NotifyMode], which also reads $HV_NOTIFY.
	Notify string `json:"notify,omitempty"`
	// NotifyFinished also notifies when a working agent finishes its turn.
	// Absent means on: see [Config.NotifiesFinished].
	NotifyFinished *bool `json:"notify_finished,omitempty"`
	// OverseerMode is what `hv overseer` may do unasked: "watch", "cautious",
	// "semi" or "auto". Empty means semi. See internal/overseer.
	OverseerMode string `json:"overseer_mode,omitempty"`
	// WorktreeDir is where `hv new -worktree` puts worktrees: relative to the
	// repository (default ".hv/worktrees"), or an absolute directory that
	// holds one folder per repository. See internal/worktree.
	WorktreeDir string `json:"worktree_dir,omitempty"`
	// RecordAll records every pane the daemon starts to an asciicast file
	// (`hv record`), from the daemon's next start. Off unless the user turns
	// it on: a recording holds everything an agent prints, secrets included.
	RecordAll bool `json:"record_all,omitempty"`
	// RecordDir is where recordings go when no path is given; empty means
	// hv's cache directory (internal/record.DefaultDir).
	RecordDir string `json:"record_dir,omitempty"`
	// RecordMaxMB bounds each recording, in MiB; 0 means
	// [DefaultRecordMaxMB]. See [Config.RecordMaxBytes].
	RecordMaxMB int `json:"record_max_mb,omitempty"`
}

// DefaultRecordMaxMB is the size, in MiB, at which a recording stops.
const DefaultRecordMaxMB = 256

// RecordMaxBytes is the effective per-recording size limit in bytes. A value
// that is negative is reported (ok false) and reads as the default.
func (c Config) RecordMaxBytes() (n int64, ok bool) {
	switch {
	case c.RecordMaxMB == 0:
		return DefaultRecordMaxMB << 20, true
	case c.RecordMaxMB < 0:
		return DefaultRecordMaxMB << 20, false
	}
	return int64(c.RecordMaxMB) << 20, true
}

// NotifyEnv overrides the file's "notify" for one shell.
const NotifyEnv = "HV_NOTIFY"

// Notification modes.
const (
	NotifyOff     = "off"
	NotifyBell    = "bell"
	NotifyDesktop = "desktop"
	NotifyBoth    = "both"
	// DefaultNotify is a desktop notification and no bell. The point of
	// notifying is to reach someone who is NOT looking at hv, which only a
	// desktop notification can do: a bell rings in a terminal that may be
	// minimised, and the daemon — which notifies when no Console is open —
	// has no terminal to ring at all. docs/HV.md has the whole argument.
	DefaultNotify = NotifyDesktop
)

// NotifyMode is the effective notification mode: $HV_NOTIFY, else the file's
// "notify", else [DefaultNotify]. A value that is none of the four is
// reported (ok false) and reads as the default, so a typo neither silences
// hv nor makes it louder than it was.
func (c Config) NotifyMode() (mode string, ok bool) {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(NotifyEnv)))
	if v == "" {
		v = strings.ToLower(strings.TrimSpace(c.Notify))
	}
	switch v {
	case "":
		return DefaultNotify, true
	case NotifyOff, NotifyBell, NotifyDesktop, NotifyBoth:
		return v, true
	}
	return DefaultNotify, false
}

// NotifiesFinished reports whether finishing a turn notifies too. On unless
// the file says "notify_finished": false: an agent that finished is ready for
// its next task, which for an agent run without permission prompts is the only
// time it ever waits on you.
func (c Config) NotifiesFinished() bool {
	return c.NotifyFinished == nil || *c.NotifyFinished
}

// SkipPermissionsFlag is the Claude Code flag SkipPermissions adds.
const SkipPermissionsFlag = "--dangerously-skip-permissions"

// DefaultCommand is what a new pane runs when nothing says otherwise.
var DefaultCommand = []string{"claude"}

// Path returns where the config file is looked for.
func Path() (string, error) {
	if p := strings.TrimSpace(os.Getenv(PathEnv)); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("config: cannot locate your config directory: %w", err)
	}
	return filepath.Join(dir, "hv", "config.json"), nil
}

// LoadFile reads the file alone, without the environment: what [Save] should
// be handed back. With no file it returns the zero Config and a nil error.
func LoadFile() (Config, error) {
	var c Config
	path, err := Path()
	if err != nil {
		return c, err
	}
	raw, rerr := os.ReadFile(path)
	switch {
	case rerr == nil:
		if jerr := json.Unmarshal(raw, &c); jerr != nil {
			return Config{}, fmt.Errorf("config: %s is not valid JSON: %w", path, jerr)
		}
	case !errors.Is(rerr, fs.ErrNotExist):
		return c, fmt.Errorf("config: %w", rerr)
	}
	return c, nil
}

// Save writes the config file, creating its directory. It refuses to replace a
// file it could not have read: saving over somebody's broken JSON would throw
// away whatever they were in the middle of writing.
func Save(c Config) error {
	path, err := Path()
	if err != nil {
		return err
	}
	if _, err := LoadFile(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// atomicio writes a sibling temp file, fsyncs it and renames it over the
	// target, so a crash or a failed write leaves the old config intact and
	// no .tmp file behind.
	if err := atomicio.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

// Load reads the file and applies the environment on top. With no file it
// returns the zero Config and a nil error.
func Load() (Config, error) {
	c, err := LoadFile()
	if v := os.Getenv(ProjectsEnv); strings.TrimSpace(v) != "" {
		c.ProjectRoots = append(c.ProjectRoots, filepath.SplitList(v)...)
	}
	if v := strings.TrimSpace(os.Getenv(AgentEnv)); v != "" {
		c.Agent = v
	}
	if v := strings.Fields(os.Getenv(CommandEnv)); len(v) > 0 {
		// The most specific thing the user said wins: a whole command for
		// this shell beats the file's choice of agent.
		c.Command, c.Agent = v, ""
	}
	return c, err
}

// PaneCommand is the command a new pane should run: the default agent's, with
// skip_permissions applied. A default agent that names nothing hv knows falls
// back to the command (or the built-in default) rather than to no agent at
// all; AgentCommand("") reports the problem.
func (c Config) PaneCommand() []string {
	if cmd, err := c.AgentCommand(""); err == nil {
		return cmd
	}
	c.Agent = ""
	cmd, _ := c.AgentCommand("")
	return cmd
}

// Roots is where to look for projects: the configured roots, or — when none
// are configured — the conventional places under the home directory that
// actually exist.
func (c Config) Roots() []string {
	if len(c.ProjectRoots) > 0 {
		out := make([]string, 0, len(c.ProjectRoots))
		for _, r := range c.ProjectRoots {
			if r = expandHome(strings.TrimSpace(r)); r != "" {
				out = append(out, r)
			}
		}
		return out
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	out := []string{home}
	for _, name := range []string{"projects", "dev", "src", "code", "repos", "work", "git", "source"} {
		p := filepath.Join(home, name)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}
