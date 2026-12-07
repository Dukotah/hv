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
//	  "command": ["claude"]
//	}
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
)

// Config is the file's contents.
type Config struct {
	// ProjectRoots are directories whose git repositories the project picker
	// offers. A root that is itself a repository is offered too.
	ProjectRoots []string `json:"project_roots,omitempty"`
	// Command is what a new pane runs; empty means the built-in default.
	Command []string `json:"command,omitempty"`
	// SkipPermissions starts Claude agents with --dangerously-skip-permissions,
	// so they do not stop to ask before editing files or running commands.
	// Off unless the user turns it on: it is exactly as dangerous as its name.
	SkipPermissions bool `json:"skip_permissions,omitempty"`
	// NoMouse and NoBanner turn off things that are on by default.
	NoMouse  bool `json:"no_mouse,omitempty"`
	NoBanner bool `json:"no_banner,omitempty"`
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
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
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
	if v := strings.Fields(os.Getenv(CommandEnv)); len(v) > 0 {
		c.Command = v
	}
	return c, err
}

// PaneCommand is the command a new pane should run.
func (c Config) PaneCommand() []string {
	cmd := append([]string(nil), DefaultCommand...)
	if len(c.Command) > 0 {
		cmd = append([]string(nil), c.Command...)
	}
	if c.SkipPermissions && isClaude(cmd[0]) {
		for _, a := range cmd {
			if a == SkipPermissionsFlag {
				return cmd
			}
		}
		cmd = append(cmd, SkipPermissionsFlag)
	}
	return cmd
}

// isClaude reports whether a command is Claude Code. The flag is Claude's own;
// handing it to some other agent would be an error at best.
func isClaude(arg0 string) bool {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(arg0, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base == "claude"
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
