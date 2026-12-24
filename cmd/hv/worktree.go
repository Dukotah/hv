package main

// This file is `hv new -worktree` and `hv worktree ls|rm`: an agent in a git
// worktree of its own, so several can work on one repository without editing
// each other's files. internal/worktree has the rules; this is flags, output
// and the one check only the CLI can make — that no agent is still running in
// a worktree about to be removed.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/worktree"
)

// worktreeFlag is -worktree, whose name is optional: `-worktree` alone, or
// `-worktree NAME` (worktreeArgs), or `-worktree=NAME`.
type worktreeFlag struct {
	on   bool
	name string
}

func (f *worktreeFlag) String() string { return f.name }

// IsBoolFlag lets `-worktree` stand alone.
func (f *worktreeFlag) IsBoolFlag() bool { return true }

func (f *worktreeFlag) Set(v string) error {
	switch v {
	case "true":
		f.on, f.name = true, ""
	case "false":
		f.on, f.name = false, ""
	default:
		if err := worktree.ValidName(v); err != nil {
			return err
		}
		f.on, f.name = true, v
	}
	return nil
}

// worktreeArgs turns `-worktree NAME` into `-worktree=NAME`, because Go's
// flag package reads a bool-like flag's next word as the first positional
// argument — the command to run — and `hv new -worktree api` would try to run
// a program called api. A word after -worktree that starts with "-", or a
// "--", is not a name.
func worktreeArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		if (a == "-worktree" || a == "--worktree") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			out = append(out, "-worktree="+args[i+1])
			i++
			continue
		}
		out = append(out, a)
	}
	return out
}

// newWorktree makes the worktree `hv new -worktree` starts in, and says so.
func newWorktree(cwd, name, session, agent string, command []string, reuse bool) (worktree.Worktree, error) {
	o := worktree.CreateOptions{Name: name, Reuse: reuse, Dir: loadConfig().WorktreeDir, By: worktree.ByUser}
	if o.Name == "" {
		src := session
		if src == "" {
			src = agent
		}
		o.Name, o.Unique = agentapi.WorktreeName(src, command), true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	w, created, err := worktree.Create(ctx, cwd, o)
	if err != nil {
		return w, fmt.Errorf("worktree: %w", err)
	}
	verb := "made"
	if !created {
		verb = "using"
	}
	fmt.Fprintf(os.Stderr, "hv: %s worktree %s on branch %s at %s\n", verb, w.Name, w.Branch, w.Path)
	return w, nil
}

// keptWorktreeNote tells the person who just killed an agent that its
// worktree is still there, and how to remove it. `hv kill` never removes one:
// the work in it may not be committed.
func keptWorktreeNote(list []daemon.SessionInfo, id string) {
	for _, s := range list {
		if s.ID != id {
			continue
		}
		if w, ok := worktree.Of(sessionDir(s)); ok {
			fmt.Printf("  its worktree is kept: %s (branch %s); `hv worktree rm %s` removes it\n", w.Path, w.Branch, w.Name)
		}
	}
}

func sessionDir(s daemon.SessionInfo) string {
	if len(s.Panes) > 0 && s.Panes[0].CWD != "" {
		return s.Panes[0].CWD
	}
	return s.CWD
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// agentsIn is the live hv agents whose directory is inside dir. With no
// daemon running there are none; a daemon that cannot be asked is an error,
// because "none" would then be a guess.
func agentsIn(ctx context.Context, dir string) ([]string, error) {
	c, err := dialDaemon(ctx)
	if errors.Is(err, daemon.ErrNotRunning) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	list, err := c.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range list {
		if len(s.Panes) == 0 || s.Panes[0].Exited {
			continue
		}
		if d := sessionDir(s); d != "" && within(filepath.Clean(d), filepath.Clean(dir)) {
			out = append(out, s.Name)
		}
	}
	return out, nil
}

// worktreeDoc is one row of `hv worktree ls -json`.
type worktreeDoc struct {
	worktree.Worktree
	Changes *worktree.Changes `json:"changes,omitempty"`
	// ChangesError says why Changes could not be read.
	ChangesError string   `json:"changesError,omitempty"`
	Agents       []string `json:"agents"`
}

// runWorktree implements `hv worktree ls|rm`.
func runWorktree(args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(os.Stderr, "hv: worktree needs a subcommand: ls, or rm <name>")
		return exitUsage
	}
	switch args[0] {
	case "ls", "list":
		return runWorktreeLs(args[1:], os.Stdout)
	case "rm", "remove":
		return runWorktreeRm(args[1:], os.Stdout)
	}
	fmt.Fprintf(os.Stderr, "hv: unknown worktree subcommand %q (want ls or rm)\n", args[0])
	return exitUsage
}

func worktreeRepoDir(flagDir string) string {
	if flagDir != "" {
		return flagDir
	}
	wd, _ := os.Getwd()
	return wd
}

func runWorktreeLs(args []string, w io.Writer) int {
	fs := newFlagSet("worktree ls")
	dir := fs.String("dir", "", "the repository (default: the current directory's)")
	asJSON := fs.Bool("json", false, "print JSON")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, err := worktree.List(ctx, worktreeRepoDir(*dir))
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return exitError
	}
	docs := make([]worktreeDoc, 0, len(list))
	for _, wt := range list {
		d := worktreeDoc{Worktree: wt, Agents: []string{}}
		if c, err := worktree.Check(ctx, wt); err == nil {
			d.Changes = &c
		} else {
			d.ChangesError = err.Error()
		}
		if names, err := agentsIn(ctx, wt.Path); err == nil && names != nil {
			d.Agents = names
		}
		docs = append(docs, d)
	}
	if *asJSON {
		if err := writeJSON(w, docs); err != nil {
			return exitFor(err)
		}
		return exitOK
	}
	if len(docs) == 0 {
		fmt.Fprintln(w, "no worktrees made by hv in this repository")
		return exitOK
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tBRANCH\tAGENT\tCHANGES\tPATH")
	for _, d := range docs {
		agent := strings.Join(d.Agents, ",")
		if agent == "" {
			agent = "-"
		}
		changes := "unknown: " + d.ChangesError
		if d.Changes != nil {
			changes = d.Changes.String()
		}
		branch := d.Branch
		if branch == "" {
			branch = "(detached)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.Name, branch, agent, changes, d.Path)
	}
	_ = tw.Flush()
	return exitOK
}

func runWorktreeRm(args []string, w io.Writer) int {
	fs := newFlagSet("worktree rm")
	dir := fs.String("dir", "", "the repository (default: the current directory's)")
	force := fs.Bool("force", false, "remove even with uncommitted changes (lost) or commits on no other branch (the branch is kept)")
	names, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(names) == 0 {
		fmt.Fprintln(os.Stderr, "hv: worktree rm needs a worktree name (`hv worktree ls` lists them)")
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	repo := worktreeRepoDir(*dir)
	rc := exitOK
	for _, name := range names {
		if c := removeWorktree(ctx, w, repo, name, *force); c != exitOK {
			rc = c
		}
	}
	return rc
}

func removeWorktree(ctx context.Context, w io.Writer, repo, name string, force bool) int {
	wt, err := worktree.Find(ctx, repo, name)
	if err != nil {
		return worktreeExit(err)
	}
	// Not even -force removes the directory an agent is working in: kill the
	// agent first, so that the order of the two is the person's decision.
	agents, err := agentsIn(ctx, wt.Path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: cannot tell whether an agent is working in %s, so it was left alone: %v\n", wt.Path, err)
		return exitError
	}
	if len(agents) > 0 {
		fmt.Fprintf(os.Stderr, "hv: %s is in use by %s; `hv kill %s` first\n", wt.Name, strings.Join(agents, ", "), agents[0])
		return exitRefused
	}
	r, err := worktree.Remove(ctx, repo, name, worktree.RemoveOptions{Force: force})
	if err != nil {
		return worktreeExit(err)
	}
	fmt.Fprintf(w, "removed %s (%s)\n", r.Worktree.Path, r.Changes)
	switch {
	case r.BranchDeleted:
		fmt.Fprintf(w, "  deleted branch %s\n", worktree.BranchPrefix+r.Worktree.Name)
	case r.BranchKept != "":
		fmt.Fprintf(w, "  kept its branch: %s\n", r.BranchKept)
	}
	return exitOK
}

// worktreeExit maps worktree errors onto the agent API's exit codes.
func worktreeExit(err error) int {
	fmt.Fprintf(os.Stderr, "hv: %v\n", err)
	switch {
	case errors.Is(err, worktree.ErrNotFound):
		return exitNotFound
	case errors.Is(err, worktree.ErrUnsafe), errors.Is(err, worktree.ErrRefused):
		return exitRefused
	}
	return exitError
}

// worktreeDirSummary is `hv config`'s worktrees line.
func worktreeDirSummary(setting string) string {
	switch {
	case strings.TrimSpace(setting) == "":
		return worktree.DefaultDir + " in each repository (\"worktree_dir\" changes it)"
	case filepath.IsAbs(setting):
		return filepath.Join(setting, "<repository>") + " (worktree_dir)"
	}
	return setting + " in each repository (worktree_dir)"
}
