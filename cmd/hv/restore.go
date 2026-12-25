package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/Dukotah/hv/internal/remote"
	"github.com/Dukotah/hv/internal/roster"
)

// runRestore implements `hv restore`: start again the agents that were running
// when hv last stopped without shutting them down.
func runRestore(args []string) int {
	fs := newFlagSet("restore")
	forget := fs.Bool("forget", false, "drop the list instead of bringing the agents back")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}

	dctx, dcancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer dcancel()
	// The daemon first: starting one is what turns the last run's roster into
	// the list read below.
	c, err := ensureDaemon(dctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}
	defer c.Close()

	lost := roster.Lost()
	// Every pane may wait for its old process and watch a continue; a long
	// roster gets the time that takes.
	budget := 60 * time.Second
	if n := totalPanes(lost); time.Duration(n)*20*time.Second > budget {
		budget = time.Duration(n) * 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	if *forget {
		if err := roster.Forget(); err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		fmt.Printf("forgot %d agent(s)\n", len(lost))
		return 0
	}
	if len(lost) == 0 {
		fmt.Println("nothing to bring back: no agents were lost when hv last stopped")
		return 0
	}

	running := map[string]bool{}
	if list, err := c.ListSessions(ctx); err == nil {
		for _, s := range list {
			running[s.Name] = true
		}
	}
	mgr := remote.New(c, remote.Options{Name: clientName()})
	defer func() { _ = mgr.Close() }()
	w, h := terminalSize(0, 0)
	batch := roster.NewRestoreBatch(lost)
	failed, back, fresh := 0, 0, 0
	for _, e := range lost {
		if running[e.Name] {
			fmt.Printf("  %-20s already running\n", e.Name)
			continue
		}
		r := batch.BringSession(ctx, e, mgr, w, h)
		failed += r.Count(roster.Failed)
		back += r.Count(roster.Back)
		fresh += r.Count(roster.Fresh)
		if line := r.Partial(); line != "" {
			fmt.Println(line)
		}
		for _, p := range r.Panes {
			if p.Outcome == roster.Background {
				fmt.Println(p.Notice)
				continue
			}
			fmt.Printf("  %-20s %s\n", p.Label, p)
		}
		if r.Layout != nil {
			fmt.Printf("  %-20s layout not fully restored: %v\n", e.Name, r.Layout)
		}
	}
	if failed > 0 {
		// Keep the list: the ones that worked are skipped as running next time.
		fmt.Printf("%d pane(s) did not come back; the list is kept (`hv restore -forget` drops it)\n", failed)
		return 1
	}
	if err := roster.Forget(); err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
	}
	if fresh > 0 {
		// A pane started fresh is running, so the restore succeeded; the line
		// above it says which conversation it could not reopen and why.
		fmt.Printf("%d pane(s) started in a new conversation instead of reopening one (see above)\n", fresh)
	}
	if back+fresh > 0 {
		fmt.Println("run `hv` to see them")
	}
	return 0
}

// totalPanes is how many panes the entries hold between them.
func totalPanes(list []roster.Entry) int {
	n := 0
	for _, e := range list {
		n += len(e.PaneList())
	}
	return n
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
