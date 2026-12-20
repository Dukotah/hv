package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
)

// clientStarter is roster.Starter over the daemon client: how `hv restore`
// starts a lost agent, watches it, and replaces it if a continue failed.
type clientStarter struct {
	c *daemon.Client
	e roster.Entry
	// cols and rows are for an entry that does not know its own size.
	cols, rows int
	id         string
}

func (s *clientStarter) Start(ctx context.Context, cmd []string) error {
	cols, rows := s.e.Size(s.cols, s.rows)
	info, err := s.c.CreateSession(ctx, daemon.SessionCreateRequest{
		Name: s.e.Name, CWD: s.e.Dir, Command: cmd, Cols: cols, Rows: rows,
	})
	s.id = info.ID
	return err
}

func (s *clientStarter) Exited(ctx context.Context) (bool, error) {
	list, err := s.c.ListSessions(ctx)
	if err != nil {
		return false, err
	}
	for _, in := range list {
		if in.ID != s.id {
			continue
		}
		for _, p := range in.Panes {
			if !p.Exited {
				return false, nil
			}
		}
		return true, nil
	}
	// Gone from the list altogether: the daemon reaped it.
	return true, nil
}

func (s *clientStarter) Discard(ctx context.Context) error {
	if s.id == "" {
		return nil
	}
	err := s.c.KillSession(ctx, s.id, true)
	if err != nil && strings.Contains(err.Error(), "not found") {
		return nil
	}
	return err
}

// paneRoots is fleet.HarnessSource.Roots for the panes mgr holds: the pid of
// every live pane's child. It is what lets an agent that is a grandchild of its
// pane (codex.cmd → node → codex on Windows) still be joined to the pane, so
// hv reads its screen and knows it is its own. Cached for a second, as
// paneScreen's list is, because one poll asks once per agent.
func paneRoots(mgr session.Manager) func(ctx context.Context) map[int]bool {
	if mgr == nil {
		return nil
	}
	var (
		mu   sync.Mutex
		at   time.Time
		pids map[int]bool
	)
	return func(ctx context.Context) map[int]bool {
		mu.Lock()
		defer mu.Unlock()
		if pids != nil && time.Since(at) < time.Second {
			return pids
		}
		list, err := mgr.List(ctx)
		if err != nil {
			return pids
		}
		next := map[int]bool{}
		for _, in := range list {
			for _, p := range in.Panes {
				if p.Pid > 0 && !p.Exited {
					next[p.Pid] = true
				}
			}
		}
		pids, at = next, time.Now()
		return pids
	}
}

// agentCommand resolves `-agent <name>` for hv new and hv open. An empty name
// is the configured default.
func agentCommand(cfg config.Config, name string) ([]string, error) {
	if strings.TrimSpace(name) == "" {
		return cfg.PaneCommand(), nil
	}
	return cfg.AgentCommand(name)
}

// printAgents is the agent half of `hv config`.
func printAgents(w io.Writer, cfg config.Config) {
	def := cfg.DefaultAgentName()
	if def == "" {
		def = "(not a known agent: runs as a plain pane)"
	}
	fmt.Fprintf(w, "default agent: %s\n", def)
	if _, err := cfg.AgentCommand(""); err != nil {
		fmt.Fprintf(w, "  problem: %v\n", err)
	}
	fmt.Fprintln(w, "agents on this machine (hv new -agent NAME, or tab in the Console's new-agent box):")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	choices := cfg.Choices(nil)
	for _, ch := range choices {
		fmt.Fprintf(tw, "  %s\t%s\n", ch.Name, strings.Join(ch.Command, " "))
	}
	_ = tw.Flush()
	var missing []string
	for _, a := range agents.All() {
		found := false
		for _, ch := range choices {
			if strings.EqualFold(ch.Name, a.Name) {
				found = true
			}
		}
		if !found {
			missing = append(missing, a.Name)
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(w, "  not installed: %s\n", strings.Join(missing, ", "))
	}
}
