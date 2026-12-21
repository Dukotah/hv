package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/roster"
)

// runRestore implements `hv restore`: start again the agents that were running
// when hv last stopped without shutting them down.
func runRestore(args []string) int {
	fs := newFlagSet("restore")
	forget := fs.Bool("forget", false, "drop the list instead of bringing the agents back")
	if code, done := parseFlags(fs, args); done {
		return code
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The daemon first: starting one is what turns the last run's roster into
	// the list read below.
	c, err := ensureDaemon(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}
	defer c.Close()

	lost := roster.Lost()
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
	w, h := terminalSize(0, 0)
	var batch roster.RestoreBatch
	failed, background := 0, 0
	for _, e := range lost {
		switch {
		case running[e.Name]:
			fmt.Printf("  %-20s already running\n", e.Name)
			continue
		case !isDir(e.Dir):
			fmt.Printf("  %-20s skipped: %s is gone\n", e.Name, e.Dir)
			continue
		}
		cmd, notice, err := batch.Bring(ctx, e, &clientStarter{c: c, e: e, cols: w, rows: h})
		if notice != "" {
			background++
			fmt.Println(notice)
			continue
		}
		if err != nil {
			failed++
			fmt.Printf("  %-20s FAILED: %v\n", e.Name, err)
			continue
		}
		fmt.Printf("  %-20s back  (%s)\n", e.Name, strings.Join(cmd, " "))
	}
	if failed > 0 {
		// Keep the list: the ones that worked are skipped as running next time.
		return 1
	}
	if err := roster.Forget(); err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
	}
	if background != len(lost) {
		fmt.Println("run `hv` to see them")
	}
	return 0
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
