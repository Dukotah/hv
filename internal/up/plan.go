package up

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/worktree"
)

// Resolver turns an agent name into the command that starts it; "" is the
// configured default. config.Config.AgentCommand is one.
type Resolver func(agent string) ([]string, error)

// Check checks f against the machine, before anything starts: each folder
// exists, each agent resolves to a command (which it records in Pane.Argv),
// and each worktree pane is in a git repository. The error is every
// problem found, each naming a line.
func Check(ctx context.Context, display string, f *File, resolve Resolver) error {
	e := &errs{file: display}
	for _, s := range f.Sessions {
		for _, p := range s.Panes() {
			if st, err := os.Stat(p.Abs); err != nil || !st.IsDir() {
				what := "does not exist"
				if err == nil {
					what = "is not a folder"
				}
				e.add(p.dirPos, p.path+".dir", "%s %s (it is relative to %s)", p.Abs, what, f.Dir)
				continue
			}
			switch {
			case len(p.Command) > 0:
				p.Argv = slices.Clone(p.Command)
			default:
				argv, err := resolve(p.Agent)
				if err != nil {
					pos := p.agentPos
					if pos.Line == 0 {
						pos = p.Pos
					}
					e.add(pos, p.path+".agent", "%v", err)
					continue
				}
				p.Argv = argv
			}
			if p.Worktree != "" {
				if _, err := worktree.Root(ctx, p.Abs); err != nil {
					e.add(p.worktreePos, p.path+".worktree", "%s is not in a git repository, so there is no worktree to make: %v", p.Abs, err)
				}
			}
		}
	}
	return e.err()
}

// Action is what hv up does with one session.
type Action int

const (
	// Start: not running; hv up starts it.
	Start Action = iota
	// Running: this file started it and it is still there; left alone.
	Running
	// Taken: a session of that name is running that this file did not
	// start; left alone, and hv down will not stop it.
	Taken
	// Duplicate: an agent it would start is already running in that
	// folder, in a session of another name; not started a second time.
	Duplicate
)

// SessionPlan is what hv up will do with one session, and why.
type SessionPlan struct {
	Session *Session
	Action  Action
	// Why explains anything but Start.
	Why string
	// ID is the live session, for Running and Taken.
	ID string
}

// Plan decides, for each session in f, whether to start it. origin is
// [Origin] of the file; live is what the daemon is running.
//
// A session is the file's when a live session has its name and the file's
// origin; it is then left alone, however it has changed since. A live
// session with the name and another origin is a person's (or another
// file's), and is left alone too. Last, a session is not started when an
// agent it would start is already running in the same folder in another
// session: starting a second copy of an agent in one folder is never what
// "bring my agents up" means. A pane in a worktree is exempt: its folder is
// its own.
func Plan(f *File, origin string, live []daemon.SessionInfo) []SessionPlan {
	out := make([]SessionPlan, 0, len(f.Sessions))
	for _, s := range f.Sessions {
		sp := SessionPlan{Session: s, Action: Start}
		for _, l := range live {
			if l.Name != s.Name {
				continue
			}
			sp.ID = l.ID
			if l.Origin == origin {
				sp.Action, sp.Why = Running, "already running"
			} else {
				sp.Action = Taken
				sp.Why = fmt.Sprintf("a session called %s is already running that this file did not start; left alone", s.Name)
			}
			break
		}
		if sp.Action == Start {
			if why, id := duplicate(s, live); why != "" {
				sp.Action, sp.Why, sp.ID = Duplicate, why, id
			}
		}
		out = append(out, sp)
	}
	return out
}

// duplicate says which agent of s already runs in its folder, and where.
func duplicate(s *Session, live []daemon.SessionInfo) (string, string) {
	for _, p := range s.Panes() {
		if p.Worktree != "" || len(p.Argv) == 0 {
			continue
		}
		want, ok := agents.Identify(p.Argv)
		if !ok {
			continue // a plain command (a test watcher) may run twice
		}
		for _, l := range live {
			for _, lp := range l.Panes {
				dir := lp.CWD
				if dir == "" {
					dir = l.CWD
				}
				if lp.Exited || !sameDir(dir, p.Abs) {
					continue
				}
				if got, ok := agents.Identify(lp.Command); ok && got.Name == want.Name {
					name := l.Name
					if name == "" {
						name = l.ID
					}
					return fmt.Sprintf("%s is already running in %s (session %s); not started a second time", want.Name, p.Dir, name), l.ID
				}
			}
		}
	}
	return "", ""
}

func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// Tree is the session's layout as session.Build takes it, and the pane
// each leaf stands for. A split of more than two panes becomes nested
// two-way splits that share the space evenly.
func (s *Session) Tree() (layout.WorkspaceDoc, map[layout.ID]*Pane) {
	panes := map[layout.ID]*Pane{}
	leaf, split := 0, 0
	var focus layout.ID
	var build func(n *Node) *layout.NodeDoc
	build = func(n *Node) *layout.NodeDoc {
		if n.Pane != nil {
			leaf++
			id := layout.ID(fmt.Sprintf("p%d", leaf))
			panes[id] = n.Pane
			if n.Pane.Focus {
				focus = id
			}
			return &layout.NodeDoc{ID: id}
		}
		var fold func(kids []*Node, ratio float64) *layout.NodeDoc
		fold = func(kids []*Node, ratio float64) *layout.NodeDoc {
			if len(kids) == 1 {
				return build(kids[0])
			}
			split++
			id := layout.ID(fmt.Sprintf("s%d", split))
			if ratio == 0 {
				ratio = 1 / float64(len(kids))
			}
			return &layout.NodeDoc{ID: id, Orient: n.Split, Ratio: ratio, A: build(kids[0]), B: fold(kids[1:], 0)}
		}
		return fold(n.Children, n.Ratio)
	}
	root := build(s.Root)
	if focus == "" {
		focus = "p1"
	}
	return layout.WorkspaceDoc{Name: "main", Root: root, Focus: focus}, panes
}

// Owned is the live sessions the file at origin started: what hv down stops.
func Owned(origin string, live []daemon.SessionInfo) []daemon.SessionInfo {
	var out []daemon.SessionInfo
	for _, l := range live {
		if l.Origin != "" && l.Origin == origin {
			out = append(out, l)
		}
	}
	return out
}

// Find is the file hv up uses when none is named: hv.json in dir or the
// nearest folder above it that has one.
func Find(dir string) (string, error) {
	d, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		p := filepath.Join(d, DefaultName)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		up := filepath.Dir(d)
		if up == d {
			return "", fmt.Errorf("no %s here or in any folder above %s (hv up -init writes one from what is running)", DefaultName, dir)
		}
		d = up
	}
}

// Load reads and parses the file at path. display is the name errors use.
func Load(display, path string) (*File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	fh, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	data, err := io.ReadAll(io.LimitReader(fh, MaxSize+1))
	if err != nil {
		return nil, err
	}
	return Parse(display, abs, data)
}

// Describe is one line saying what a session's panes are, for the plan.
func Describe(s *Session) string {
	panes := s.Panes()
	labels := make([]string, len(panes))
	for i, p := range panes {
		labels[i] = p.Label()
	}
	return strings.Join(labels, "; ")
}
