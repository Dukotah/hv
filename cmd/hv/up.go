package main

// This file is `hv up` and `hv down`: start the agents a checked-in file
// describes, in their layout, and stop exactly those again. internal/up has
// the format and the plan; session.Build makes each session, the same way
// `hv restore` brings one back.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/remote"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/up"
	"github.com/Dukotah/hv/internal/worktree"
)

// upFileArg is the file named by -f or as the one argument; both is an error.
func upFileArg(flagged string, rest []string) (string, error) {
	switch {
	case len(rest) > 1:
		return "", fmt.Errorf("takes one file, not %d", len(rest))
	case len(rest) == 1 && flagged != "":
		return "", errors.New("give the file with -f or as an argument, not both")
	case len(rest) == 1:
		return rest[0], nil
	}
	return flagged, nil
}

// upPath finds the file: the one named, or hv.json here or above. display is
// how output names it.
func upPath(named string) (path, display string, err error) {
	if named == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", "", err
		}
		if named, err = up.Find(wd); err != nil {
			return "", "", err
		}
	}
	path, err = filepath.Abs(named)
	if err != nil {
		return "", "", err
	}
	display = named
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(wd, path); err == nil && !strings.HasPrefix(rel, "..") {
			display = rel
		}
	}
	return path, display, nil
}

// printProblems prints every problem in a file, one per line.
func printProblems(w io.Writer, err error) {
	var multi interface{ Unwrap() []error }
	if errors.As(err, &multi) {
		for _, e := range multi.Unwrap() {
			fmt.Fprintf(w, "hv: %v\n", e)
		}
		return
	}
	fmt.Fprintf(w, "hv: %v\n", err)
}

// runUp implements `hv up [-f file] [-d] [-dry-run] [-init]`.
func runUp(args []string) int {
	fs := newFlagSet("up")
	file := fs.String("f", "", "the file to read (default: hv.json here or in the nearest folder above)")
	detached := fs.Bool("d", false, "start the sessions but do not attach")
	dry := fs.Bool("dry-run", false, "print what would start, and start nothing")
	initFile := fs.Bool("init", false, "write a starter file from the agents running now")
	rest, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	named, err := upFileArg(*file, rest)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: up %v\n", err)
		return exitUsage
	}
	if *initFile {
		return runUpInit(named)
	}
	path, display, err := upPath(named)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	}
	f, err := up.Load(display, path)
	if err != nil {
		printProblems(os.Stderr, err)
		return exitUsage
	}
	cfg := loadConfig()
	cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = up.Check(cctx, display, f, cfg.AgentCommand)
	ccancel()
	if err != nil {
		printProblems(os.Stderr, err)
		fmt.Fprintln(os.Stderr, "hv: nothing was started")
		return exitUsage
	}
	origin := up.Origin(f.Path)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second+time.Duration(len(f.Sessions))*30*time.Second)
	defer cancel()
	var c *daemon.Client
	if *dry {
		// Asking never changes anything: a dry run does not start a daemon.
		c, err = dialDaemon(ctx)
		if errors.Is(err, daemon.ErrNotRunning) {
			c, err = nil, nil
		}
	} else {
		c, err = ensureDaemon(ctx)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	}
	var live []daemon.SessionInfo
	if c != nil {
		defer func() { _ = c.Close() }()
		if live, err = c.ListSessions(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "hv: list sessions: %v\n", err)
			return exitError
		}
	}
	plans := up.Plan(f, origin, live)
	if *dry {
		printUpPlan(os.Stdout, display, plans)
		return exitOK
	}

	w, h := terminalSize(0, 0)
	mgr := remote.New(c, remote.Options{Name: clientName()})
	defer func() { _ = mgr.Close() }()
	code = exitOK
	attach := ""
	fmt.Printf("%s:\n", display)
	for _, p := range plans {
		s := p.Session
		if p.Action != up.Start {
			fmt.Printf("  %-20s %s\n", s.Name, p.Why)
			if p.Action == up.Running && attach == "" {
				attach = s.Name
			}
			continue
		}
		built, ok := upStart(ctx, mgr, cfg.WorktreeDir, origin, s, w, h)
		if !ok {
			code = exitError
		}
		if built.ID == "" {
			continue
		}
		if attach == "" {
			attach = s.Name
		}
		if in, err := mgr.Get(ctx, built.ID); err == nil && in.Origin != origin {
			fmt.Printf("  %-20s note: the running daemon does not record which file started a session, so `hv down` will not find it; `hv restart` moves to this build's daemon\n", s.Name)
		}
		if s.Prompt != "" {
			upPrompt(ctx, c, s, built)
		}
	}
	if code != exitOK || *detached || attach == "" || !interactive() {
		return code
	}
	_ = mgr.Close()
	_ = c.Close()
	return runAttach([]string{attach})
}

// printUpPlan is the dry run.
func printUpPlan(w io.Writer, display string, plans []up.SessionPlan) {
	fmt.Fprintf(w, "%s (dry run: nothing is started):\n", display)
	for _, p := range plans {
		s := p.Session
		if p.Action != up.Start {
			fmt.Fprintf(w, "  %-20s %s\n", s.Name, p.Why)
			continue
		}
		fmt.Fprintf(w, "  %-20s would start %d pane(s)\n", s.Name, len(s.Panes()))
		upTree(w, s.Root, "    ")
		if s.Prompt != "" {
			fmt.Fprintf(w, "    then type its first prompt (%d bytes) when the agent is ready\n", len(s.Prompt))
		}
	}
}

// upTree draws a session's layout, one line a node.
func upTree(w io.Writer, n *up.Node, indent string) {
	if n == nil {
		return
	}
	if n.Pane != nil {
		focus := ""
		if n.Pane.Focus {
			focus = "  [focus]"
		}
		fmt.Fprintf(w, "%s%s: %s%s\n", indent, n.Pane.Label(), strings.Join(n.Pane.Argv, " "), focus)
		return
	}
	how := "side by side"
	if n.Split == layout.Rows {
		how = "one above the other"
	}
	share := "evenly"
	if n.Ratio > 0 {
		share = fmt.Sprintf("first takes %.0f%%", n.Ratio*100)
	}
	fmt.Fprintf(w, "%s%d panes %s, %s:\n", indent, len(n.Children), how, share)
	for _, c := range n.Children {
		upTree(w, c, indent+"  ")
	}
}

// upStart builds one session and says what became of each pane. ok is false
// when any pane did not start.
func upStart(ctx context.Context, m session.Manager, wtDir, origin string, s *up.Session, cols, rows int) (session.Built, bool) {
	tree, panes := s.Tree()
	plan := func(ctx context.Context, leaf layout.ID) (session.LeafStart, error) {
		p, ok := panes[leaf]
		if !ok {
			return session.LeafStart{}, fmt.Errorf("no pane %s in the file", leaf)
		}
		dir := p.Abs
		if p.Worktree != "" {
			wctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			wt, _, err := worktree.Create(wctx, p.Abs, worktree.CreateOptions{Name: p.Worktree, Reuse: true, Dir: wtDir, By: worktree.ByUser})
			cancel()
			if err != nil {
				return session.LeafStart{}, fmt.Errorf("worktree: %w", err)
			}
			dir = wt.Path
		}
		return session.LeafStart{Pane: session.PaneSpec{Command: p.Argv, Dir: dir}}, nil
	}
	built, err := session.Build(ctx, m, session.BuildSpec{Name: s.Name, Origin: origin, Cols: cols, Rows: rows, Tree: tree}, plan, 0)
	ok := err == nil
	for i, l := range built.Leaves {
		label := s.Name
		if len(built.Leaves) > 1 {
			label = fmt.Sprintf("%s pane %d", s.Name, i+1)
		}
		what := panes[l.Leaf].Label()
		switch {
		case l.Started():
			fmt.Printf("  %-20s started  %s\n", label, what)
		case l.Err != nil:
			ok = false
			fmt.Printf("  %-20s FAILED   %s: %v\n", label, what, l.Err)
		default:
			ok = false
			fmt.Printf("  %-20s not started  %s\n", label, what)
		}
	}
	if built.Layout != nil {
		fmt.Printf("  %-20s layout not exactly as written: %v\n", s.Name, built.Layout)
	}
	return built, ok
}

// upPrompt hands the session's first prompt to its agent: typed now if it is
// already at rest, otherwise held for the daemon to type once it is (the
// same queue as `hv send -queue`). A pane that has only just started may not
// have drawn yet, so a refusal for that is retried for a few seconds.
func upPrompt(ctx context.Context, c *daemon.Client, s *up.Session, built session.Built) {
	if len(built.Leaves) == 0 || !built.Leaves[0].Started() {
		fmt.Printf("  %-20s first prompt not sent: its first pane did not start\n", s.Name)
		return
	}
	api := newAPI(c)
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, err := api.Send(ctx, string(built.ID), s.Prompt, agentapi.SendOptions{Queue: true})
		switch {
		case err == nil && res.Queued:
			fmt.Printf("  %-20s first prompt held: the daemon types it once, when the agent is ready (hv queue %s)\n", s.Name, s.Name)
			return
		case err == nil:
			fmt.Printf("  %-20s first prompt sent\n", s.Name)
			return
		case errors.Is(err, agentapi.ErrRefused) && time.Now().Before(deadline):
			select {
			case <-ctx.Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
			continue
		}
		fmt.Printf("  %-20s first prompt not sent: %v\n", s.Name, err)
		return
	}
}

// runUpInit writes a starter file from what is running now, or a one-session
// template when nothing is. It never overwrites a file.
func runUpInit(named string) int {
	if named == "" {
		named = up.DefaultName
	}
	path, err := filepath.Abs(named)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var entries []roster.Entry
	switch c, err := dialDaemon(ctx); {
	case errors.Is(err, daemon.ErrNotRunning):
	case err != nil:
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	default:
		list, err := c.ListSessions(ctx)
		_ = c.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "hv: list sessions: %v\n", err)
			return exitError
		}
		var mine []daemon.SessionInfo
		for _, s := range list {
			if !isOverseer(s) {
				mine = append(mine, s)
			}
		}
		entries = roster.FromDaemon(mine)
	}
	dir := filepath.Dir(path)
	from := fmt.Sprintf("the %d session(s) running now", len(entries))
	if len(entries) == 0 {
		entries = []roster.Entry{{Name: filepath.Base(dir), Dir: dir}}
		from = "a one-agent template (nothing is running)"
	}
	data, err := up.Starter(dir, entries)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	}
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			fmt.Fprintf(os.Stderr, "hv: %s already exists; hv up -init never overwrites a file\n", named)
		} else {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		}
		return exitError
	}
	_, werr := fh.Write(data)
	if cerr := fh.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", werr)
		return exitError
	}
	fmt.Printf("wrote %s from %s. Edit it, then `hv up -dry-run` to check it.\n", named, from)
	return exitOK
}

// runDown implements `hv down [-f file] [-y]`: stop the sessions the file
// started, after asking. It finds them by the origin label hv up gave them,
// so a session a person started is never stopped, whatever it is called.
func runDown(args []string) int {
	fs := newFlagSet("down")
	file := fs.String("f", "", "the file whose sessions to stop (default: hv.json here or in the nearest folder above)")
	yes := fs.Bool("y", false, "stop them without asking")
	rest, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	named, err := upFileArg(*file, rest)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: down %v\n", err)
		return exitUsage
	}
	path, display, err := upPath(named)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	}
	origin := up.Origin(path)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := dialDaemon(ctx)
	if errors.Is(err, daemon.ErrNotRunning) {
		fmt.Printf("nothing that %s started is running (no daemon is running)\n", display)
		return exitOK
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	}
	defer func() { _ = c.Close() }()
	list, err := c.ListSessions(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: list sessions: %v\n", err)
		return exitError
	}
	owned := up.Owned(origin, list)
	// Sessions the file names that it did not start are left alone, and
	// said so, so nobody wonders why one is still there. The file is read
	// only for that; a file that no longer parses can still be brought down.
	if f, err := up.Load(display, path); err == nil {
		for _, p := range up.Plan(f, origin, list) {
			if p.Action == up.Taken {
				fmt.Printf("  %-20s left alone: this file did not start it\n", p.Session.Name)
			}
		}
	}
	if len(owned) == 0 {
		fmt.Printf("nothing that %s started is running\n", display)
		return exitOK
	}
	fmt.Printf("%s started %d session(s) that are running:\n", display, len(owned))
	for _, s := range owned {
		fmt.Printf("  %-20s %d pane(s)\n", s.Name, len(s.Panes))
	}
	if !*yes {
		if !interactive() {
			fmt.Fprintln(os.Stderr, "hv: not stopping anything without asking; pass -y to stop them")
			return exitUsage
		}
		fmt.Print("Stop them? Anything they are doing now is interrupted. [y/N] ")
		var answer string
		_, _ = fmt.Scanln(&answer)
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Println("left everything as it was")
			return exitOK
		}
	}
	code = exitOK
	for _, s := range owned {
		if err := c.KillSession(ctx, s.ID, false); err != nil {
			fmt.Fprintf(os.Stderr, "hv: stop %s: %v\n", s.Name, err)
			code = exitError
			continue
		}
		fmt.Printf("  %-20s stopped\n", s.Name)
		keptWorktreeNote(list, s.ID)
	}
	return code
}
