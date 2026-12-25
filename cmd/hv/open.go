package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/projects"
	"github.com/Dukotah/hv/internal/ui"
)

// loadConfig reads the user's config once per process. A broken file is
// reported, once, and the defaults are used: a typo in a config file must not
// be the reason somebody cannot reach their running agents.
var loadConfig = sync.OnceValue(func() config.Config {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v (using defaults)\n", err)
	}
	return cfg
})

// runOpen implements `hv open [name]`: go to the agent in a project, starting
// one if there is none.
//
//	hv open            list the projects hv can see
//	hv open api        the agent in the project called api
//	hv open ap         ...or the only project matching "ap"
//
// It is the command-line form of the Console's `o` picker, and it exists so
// that "work on api" is one short command from any directory. An ambiguous name
// lists the candidates and opens nothing: guessing between two repositories
// would start an agent in the wrong one.
func runOpen(args []string) int {
	fs := newFlagSet("open")
	agent := fs.String("agent", "", "agent to start if the project has none running (default: the configured one)")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	cfg := loadConfig()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	list := projects.Find(ctx, cfg.Roots())
	cancel()

	if fs.NArg() == 0 {
		if len(list) == 0 {
			fmt.Printf("no git repositories found under: %s\n", strings.Join(cfg.Roots(), ", "))
			fmt.Println("set project_roots in the config file (`hv config` shows where)")
			return 1
		}
		printProjects(os.Stdout, list)
		return 0
	}

	want := strings.Join(fs.Args(), " ")
	hits := matchProjects(list, want)
	switch len(hits) {
	case 0:
		fmt.Fprintf(os.Stderr, "hv: no project matches %q (`hv open` lists them)\n", want)
		return 1
	case 1:
	default:
		fmt.Fprintf(os.Stderr, "hv: %q matches %d projects — be more specific:\n", want, len(hits))
		printProjects(os.Stderr, hits)
		return 1
	}
	p := hits[0]

	// A session named after the project IS the agent in it; attach if it is
	// there, create it if not. runAttach and runNew already do both halves
	// properly (daemon autostart, size, the detach message), so this only
	// decides which.
	if sessionExists(p.Name) {
		return runAttach([]string{p.Name})
	}
	return runNew([]string{"-name", p.Name, "-dir", p.Dir, "-agent", *agent})
}

// matchProjects resolves a typed name: an exact name wins outright, then a
// prefix, then a substring of the name, then a substring of the path.
func matchProjects(list []projects.Project, want string) []projects.Project {
	want = strings.ToLower(strings.TrimSpace(want))
	for _, test := range []func(p projects.Project) bool{
		func(p projects.Project) bool { return strings.ToLower(p.Name) == want },
		func(p projects.Project) bool { return strings.HasPrefix(strings.ToLower(p.Name), want) },
		func(p projects.Project) bool { return strings.Contains(strings.ToLower(p.Name), want) },
		func(p projects.Project) bool { return strings.Contains(strings.ToLower(p.Dir), want) },
	} {
		var hits []projects.Project
		for _, p := range list {
			if test(p) {
				hits = append(hits, p)
			}
		}
		if len(hits) > 0 {
			return hits
		}
	}
	return nil
}

func sessionExists(name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := dialDaemon(ctx)
	if err != nil {
		return false
	}
	defer c.Close()
	list, err := c.ListSessions(ctx)
	if err != nil {
		return false
	}
	for _, s := range list {
		if s.Name == name {
			return true
		}
	}
	return false
}

func printProjects(w io.Writer, list []projects.Project) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROJECT\tLAST TOUCHED\tPATH")
	for _, p := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", p.Name, ago(p.Touched), p.Dir)
	}
	_ = tw.Flush()
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// runConfig implements `hv config`: where the file is and what is in effect.
func runConfig(args []string) int {
	fs := newFlagSet("config")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	path, err := config.Path()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}
	cfg, loadErr := config.Load()
	state := "not created yet — hv is using the defaults below"
	if loadErr != nil {
		state = "not in use — hv could not load this file"
		fmt.Fprintf(os.Stderr, "hv: %v (using defaults and any environment overrides)\n", loadErr)
	} else if _, err := os.Stat(path); err == nil {
		state = "in use"
	}
	fmt.Printf("config file:   %s (%s)\n", path, state)
	fmt.Printf("new panes run: %s\n", strings.Join(cfg.PaneCommand(), " "))
	printAgents(os.Stdout, cfg)
	fmt.Printf("notifications: %s\n", notifySummary(cfg, notify.StatusPath()))
	fmt.Printf("worktrees:     %s\n", worktreeDirSummary(cfg.WorktreeDir))
	fmt.Println("project roots:")
	for _, r := range cfg.Roots() {
		fmt.Printf("  %s\n", r)
	}
	example, _ := json.MarshalIndent(config.Config{ProjectRoots: cfg.Roots(), Command: cfg.PaneCommand()}, "", "  ")
	fmt.Printf("\nto change either, put this in the file and edit it:\n%s\n", example)
	fmt.Printf("\nor per shell: %s, %s\n", config.ProjectsEnv, config.CommandEnv)
	return 0
}

// notifySummary is `hv config`'s notifications line: the mode in effect and,
// when desktop notifications are on and the last one could not be shown, why.
// The daemon and the Console leave that in the status file at statusPath.
func notifySummary(cfg config.Config, statusPath string) string {
	mode, ok := cfg.NotifyMode()
	out := mode
	if !ok {
		out += " (the configured value is not one of off, bell, desktop, both)"
	}
	if wantsDesktop(mode) {
		if st, failed := notify.ReadStatus(statusPath); failed {
			by := ""
			if st.By != "" {
				by = ", sent by the " + st.By
			}
			out += fmt.Sprintf(" — last send failed: %s (%s%s)", st.Error, ago(st.At), by)
		}
	}
	return out
}

// usage is `hv help`. The one-line summaries are the product's surface, so they
// are written for somebody who has never seen it.
func usage(w io.Writer) {
	fmt.Fprint(w, ui.BannerASCII)
	fmt.Fprint(w, `
hv — one terminal for all your coding agents

  hv                    the Console: every agent, and which ones are waiting on you
  hv open [project]     go to the agent in a project (starts one if needed)
  hv new [-- cmd...]    start an agent here and open it
  hv new -worktree [n]  start it in a new git worktree on branch hv/<n>, beside the others
  hv attach [name]      open a running agent
  hv ls                 list the agents hv is running
  hv kill <name>...     stop one
  hv restore            bring back the agents that were running when hv last stopped
  hv worktree ls|rm     list or remove the worktrees hv made (rm refuses to lose work)
  hv ack <agent>        set a waiting agent aside until its state changes
  hv snooze <agent> [d] set it aside for d (default 1h); no agent: list them
  hv unsnooze <agent>   put it back in the list (-all: every one)

In the Console:  enter open · n new · o projects · / filter · ? all keys · q quit
Inside an agent: ctrl+] then  d back to the Console · [ scrollback · | - split · ? all keys

Closing the window never stops an agent. They run in a background daemon:

  hv restart            restart the daemon on this build and bring every agent back
  hv kill-daemon        stop the daemon (refuses while agents are running)
  hv upgrade            reload the daemon without restarting agents (not on Windows)

Setup and scripting:

  hv hooks install      let Claude Code report its exact state to hv
  hv config             show the config file and what is in effect
  hv doctor [-json]     check everything hv depends on and say how to fix it
  hv keep-awake [mode]  stop the machine sleeping while agents work
  hv -once | -json      print the agent list once and exit
  hv overseer           an agent that looks after the others and tells you what needs you
  hv overseer mode [m]  what it may do unasked: watch, cautious, semi or auto
  hv usage [-json]      tokens each agent chat has used, wherever it runs
  hv version [-json]    this build, and the running daemon's
  hv completion <shell> print a completion script (powershell, bash, zsh, fish)

Driving agents from a script or another agent (docs/AGENT-API.md):

  hv status [name]      an agent's state (-json for machines)
  hv peek <name>        print what is on an agent's screen
  hv send <name> <text> type into an agent that is idle, and submit
  hv queue [name...]    messages held by send -queue until an agent is at rest
  hv wait [name...]     sleep until an agent needs you or finishes (-for, -timeout)
  hv mcp                the same as an MCP server: claude mcp add hv -- hv mcp
`)
}
