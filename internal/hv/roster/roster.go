// Package roster remembers which agents were running, so they can be brought
// back after the daemon stops.
//
// Panes are children of the daemon. When it dies — a reboot, a crash, a forced
// kill, or on Windows simply installing a new build — every agent in it dies
// too, and until now hv then came up empty with nothing to say about what had
// been there. An agent's conversation is not lost when that happens: Claude
// Code keeps it on disk, per directory. What was lost was only the list of
// which directories had an agent in them. That list is what this keeps.
//
// The daemon writes the live roster as sessions come and go. When a daemon
// starts and finds a roster with agents in it, the daemon before it did not
// shut those agents down itself, so they are moved aside as "lost" and offered
// back: `hv restore`, or R in the Console.
package roster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/atomicio"
	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/session"
)

// DirEnv overrides where the roster files live, for tests.
const DirEnv = "HV_ROSTER_DIR"

// Entry is one agent: enough to start it again where it was.
type Entry struct {
	Name    string   `json:"name"`
	Dir     string   `json:"dir"`
	Command []string `json:"command"`
}

type file struct {
	Saved  time.Time `json:"saved"`
	Agents []Entry   `json:"agents"`
}

func dir() (string, error) {
	if v := strings.TrimSpace(os.Getenv(DirEnv)); v != "" {
		return v, os.MkdirAll(v, 0o700)
	}
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	d = filepath.Join(d, "hv")
	return d, os.MkdirAll(d, 0o700)
}

// path names a roster file. A daemon run under HV_INSTANCE keeps its own, so a
// test daemon can never offer to "restore" over the real one.
func path(kind string) (string, error) {
	d, err := dir()
	if err != nil {
		return "", err
	}
	name := kind
	if inst := strings.TrimSpace(os.Getenv(daemon.InstanceEnv)); inst != "" {
		name += "-" + filepath.Base(inst)
	}
	return filepath.Join(d, name+".json"), nil
}

func read(kind string) []Entry {
	p, err := path(kind)
	if err != nil {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var f file
	if json.Unmarshal(raw, &f) != nil {
		return nil
	}
	return f.Agents
}

func write(kind string, agents []Entry) error {
	p, err := path(kind)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(file{Saved: time.Now().UTC(), Agents: agents}, "", "  ")
	if err != nil {
		return err
	}
	return atomicio.WriteFile(p, raw, 0o600)
}

// FromSessions is the roster for a session list: one entry per session that
// still has a live pane, taken from its first one. An agent the user exited is
// not something to bring back.
func FromSessions(list []session.Info) []Entry {
	out := make([]Entry, 0, len(list))
	for _, in := range list {
		for _, p := range in.Panes {
			if p.Exited || len(p.Command) == 0 {
				continue
			}
			name := in.Name
			if name == "" {
				name = string(in.ID)
			}
			out = append(out, Entry{Name: name, Dir: p.Dir, Command: append([]string(nil), p.Command...)})
			break
		}
	}
	return out
}

// FromDaemon is FromSessions for the list a daemon client is given.
func FromDaemon(list []daemon.SessionInfo) []Entry {
	out := make([]Entry, 0, len(list))
	for _, in := range list {
		for _, p := range in.Panes {
			if p.Exited || len(p.Command) == 0 {
				continue
			}
			name := in.Name
			if name == "" {
				name = in.ID
			}
			dir := p.CWD
			if dir == "" {
				dir = in.CWD
			}
			out = append(out, Entry{Name: name, Dir: dir, Command: append([]string(nil), p.Command...)})
			break
		}
	}
	return out
}

// Save records the agents running now.
func Save(agents []Entry) error { return write("roster", agents) }

// Rotate is called once by a daemon as it starts, before it has any sessions.
// Agents still in the live roster were never shut down by the daemon that wrote
// it, so they become the lost list. An empty live roster leaves an earlier lost
// list alone: two restarts in a row must not throw the offer away.
func Rotate() (int, error) {
	live := read("roster")
	if len(live) == 0 {
		return 0, nil
	}
	if err := write("roster-lost", live); err != nil {
		return 0, err
	}
	return len(live), Save(nil)
}

// Lost is the agents that were running when hv last stopped without shutting
// them down, and that nobody has brought back or dismissed since.
func Lost() []Entry { return read("roster-lost") }

// Forget drops the lost list.
func Forget() error {
	p, err := path("roster-lost")
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Lister is the part of a session manager the watcher needs.
type Lister interface {
	List(ctx context.Context) ([]session.Info, error)
}

// Watch keeps the live roster in step with the manager until ctx ends. It
// polls rather than hooking every mutation: sessions end on their own when an
// agent exits, and a poll sees that too.
//
// The caller must stop it BEFORE shutting sessions down. A roster emptied by
// the daemon's own shutdown would say nothing was running.
func Watch(ctx context.Context, m Lister, every time.Duration, onErr func(error)) {
	last := "\x00"
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		list, err := m.List(lctx)
		cancel()
		if err == nil {
			agents := FromSessions(list)
			sig, _ := json.Marshal(agents)
			if string(sig) != last {
				if err := Save(agents); err == nil {
					last = string(sig)
				} else if onErr != nil {
					onErr(err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ResumeCommand is the command that brings an agent back. For Claude Code it
// adds --continue, which reopens the most recent conversation in that
// directory — but only when there is one on disk, because asking to continue
// nothing is an error and the pane would open already dead.
func ResumeCommand(e Entry) []string {
	cmd := append([]string(nil), e.Command...)
	if len(cmd) == 0 || !isClaude(cmd[0]) {
		return cmd
	}
	for _, a := range cmd[1:] {
		switch {
		case a == "--continue", a == "-c", a == "--resume", a == "-r", strings.HasPrefix(a, "--resume="):
			return cmd
		}
	}
	if !hasConversation(e.Dir) {
		return cmd
	}
	return append(cmd, "--continue")
}

func isClaude(arg0 string) bool {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(arg0, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base == "claude"
}

var notAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// hasConversation reports whether Claude Code has a saved conversation for a
// directory. It keeps them under <config>/projects/<the path with every
// non-alphanumeric character turned into a dash>/*.jsonl.
func hasConversation(dir string) bool {
	if dir == "" {
		return false
	}
	root := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		root = filepath.Join(home, ".claude")
	}
	hits, _ := filepath.Glob(filepath.Join(root, "projects", notAlnum.ReplaceAllString(dir, "-"), "*.jsonl"))
	return len(hits) > 0
}
