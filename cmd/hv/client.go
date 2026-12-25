package main

// This file is hv's client face: `hv new`, `hv ls`, `hv attach`, `hv kill`.
//
// It exists because a multiplexer that only runs panes inside the process you
// started it from is not a multiplexer, it is a terminal. The whole claim of the
// project — close the window, the agents keep working, open a new window and
// they are still there — is only true through the daemon. So these four verbs
// all talk to the daemon, and all of them START one if it is not already up.
//
// Autostart is deliberate. A user who has to remember to run `hv daemon` first
// will one day start an agent in a process that dies with their terminal and
// lose an hour of work to it, and will blame hv, correctly. The cost of being
// wrong in the other direction is a background process that holds no panes and
// exits on `hv kill-daemon`.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/buildinfo"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/roster"
)

// daemonStartTimeout bounds how long `hv new` waits for a daemon it just
// spawned. Generous: on Windows the first ConPTY touch and the AV scan of a
// fresh binary are both slow, and a false "daemon did not come up" sends the
// user hunting a problem that does not exist.
const daemonStartTimeout = 10 * time.Second

// dialDaemon connects to an already-running daemon. It never starts one, so a
// caller that must not spawn (ls, kill) can say so.
func dialDaemon(ctx context.Context) (*daemon.Client, error) {
	c, err := daemon.Dial(ctx, daemon.ClientOptions{Name: clientName(), Version: buildinfo.String(), Notifies: consoleNotifies})
	if err == nil && !c.Hello().Has(daemon.FeaturePaneInput) {
		staleDaemonOnce.Do(func() {
			staleDaemonNotice = "the hv daemon is from an older build: typing into agents will not work until you run `hv restart` (it restarts your agents and continues their conversations)"
			fmt.Fprintln(os.Stderr, "hv: "+staleDaemonNotice)
		})
	}
	return c, err
}

// consoleNotifies is set by the Console before it connects: its handshake
// then tells the daemon to leave notifying to it (see notifier.go). Set it
// through dialConsole, never by hand.
var consoleNotifies bool

// dialConsole connects for a process that is about to run the Console — plain
// `hv`, `hv attach`, `hv new` without -d — starting a daemon first when start
// is set. Every one of them notifies (internal/ui/notify.go), so every one
// must say so in its handshake: `hv attach` once did not, and the daemon and
// the Console both put up a toast for the same agent finishing.
func dialConsole(ctx context.Context, start bool) (*daemon.Client, error) {
	consoleNotifies = true
	if start {
		return ensureDaemon(ctx)
	}
	return dialDaemon(ctx)
}

// staleDaemonNotice is set when the running daemon predates this binary. The
// daemon is never restarted for the user: restarting it stops their agents,
// and that is their call. It is said plainly instead, here and in the Console.
var (
	staleDaemonNotice string
	staleDaemonOnce   sync.Once
)

// clientName identifies this process to the daemon. The Manager applies the
// smallest-attached-viewport rule per client name, so two consoles on one box
// must not share one: the pid is the discriminator.
func clientName() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "local"
	}
	return fmt.Sprintf("hv/%s/%d", host, os.Getpid())
}

// ensureDaemon dials the daemon, starting one if nothing answers.
//
// The started daemon is detached: its own process group, no inherited stdio
// beyond a log file, so it is not killed when this process's terminal closes.
// That is the entire point — a daemon that dies with the terminal that spawned
// it would take the user's agents with it.
func ensureDaemon(ctx context.Context) (*daemon.Client, error) {
	if c, err := dialDaemon(ctx); err == nil {
		return c, nil
	}
	if err := spawnDaemon(); err != nil {
		return nil, fmt.Errorf("start daemon: %w", err)
	}
	// Poll rather than sleep-and-hope: the daemon has to create its socket
	// directory, bind, and clear any stale endpoint before it answers.
	deadline := time.Now().Add(daemonStartTimeout)
	var last error
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		wait := time.Duration(25+attempt*25) * time.Millisecond
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		c, err := dialDaemon(ctx)
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, fmt.Errorf("daemon did not come up within %s: %w", daemonStartTimeout, last)
}

// spawnDaemon launches `hv daemon` detached from this process.
func spawnDaemon() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logPath, logFile, err := daemonLog()
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(exe, "daemon")
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Release it: a child we never Wait() for is a zombie only while this
	// process lives, and this process is about to become a console or exit.
	_ = cmd.Process.Release()
	fmt.Fprintf(os.Stderr, "hv: started daemon (log: %s)\n", logPath)
	return nil
}

// daemonLog opens the autostarted daemon's log, appending.
//
// A daemon started behind the user's back with its diagnostics thrown away is
// unsupportable: when it refuses to bind, or a pane dies on exec, this file is
// the only place that says why.
func daemonLog() (string, *os.File, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	dir = filepath.Join(dir, "hv")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	name := "daemon.log"
	if inst := strings.TrimSpace(os.Getenv(daemon.InstanceEnv)); inst != "" {
		name = "daemon-" + filepath.Base(inst) + ".log"
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", nil, err
	}
	return path, f, nil
}

// ---------------------------------------------------------------------------
// hv new
// ---------------------------------------------------------------------------

// runNew implements `hv new [flags] [-- command ...]`.
//
//	hv new                     a new session running the agent, attached
//	hv new -name api           named, so `hv attach api` works
//	hv new -dir ~/src/thing    the agent starts there
//	hv new -d                  create it and do not attach
//	hv new -agent codex        run another agent than the configured one
//	hv new -worktree [name]    in a new git worktree on branch hv/<name> (worktree.go)
//	hv new -- bash -l          run something else
func runNew(args []string) int {
	fs := newFlagSet("new")
	wt := &worktreeFlag{}
	fs.Var(wt, "worktree", "start in a new git worktree of this repository, on branch hv/<name> (-worktree, or -worktree NAME)")
	reuse := fs.Bool("reuse", false, "with -worktree: use the hv worktree or hv/<name> branch that already exists instead of refusing")
	name := fs.String("name", "", "session name (default: the directory's base name)")
	dir := fs.String("dir", "", "working directory for the first pane (default: cwd)")
	detached := fs.Bool("d", false, "create the session but do not attach")
	cols := fs.Int("cols", 0, "initial width (default: this terminal's)")
	rows := fs.Int("rows", 0, "initial height (default: this terminal's)")
	agent := fs.String("agent", "", "agent to run: claude, codex, gemini, ... (default: the configured one; hv config lists them)")
	if code, done := parseFlags(fs, worktreeArgs(args)); done {
		return code
	}
	if *reuse && !wt.on {
		fmt.Fprintln(os.Stderr, "hv: -reuse only means something with -worktree")
		return 2
	}
	command := fs.Args()
	if len(command) == 0 {
		var err error
		if command, err = agentCommand(loadConfig(), *agent); err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 2
		}
	} else if *agent != "" {
		fmt.Fprintln(os.Stderr, "hv: give -agent or a command after --, not both")
		return 2
	}

	cwd := *dir
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	if wt.on {
		w, err := newWorktree(cwd, wt.name, *name, *agent, command, *reuse)
		if err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		cwd = w.Path
	}
	sessionName := *name
	if sessionName == "" {
		sessionName = filepath.Base(cwd)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dial := ensureDaemon
	if !*detached {
		// It attaches, which runs the Console.
		dial = func(ctx context.Context) (*daemon.Client, error) { return dialConsole(ctx, true) }
	}
	c, err := dial(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}

	w, h := terminalSize(*cols, *rows)
	info, err := c.CreateSession(ctx, daemon.SessionCreateRequest{
		Name:    sessionName,
		CWD:     cwd,
		Command: command,
		Cols:    w,
		Rows:    h,
	})
	if err != nil {
		_ = c.Close()
		fmt.Fprintf(os.Stderr, "hv: create session: %v\n", err)
		if strings.Contains(err.Error(), "executable file not found") && len(command) > 0 {
			// The line above is the daemon's whole chain of wrappers; this is
			// the sentence the user can act on.
			fmt.Fprintf(os.Stderr, "hv: %s is not installed or not on your PATH. Install it, or set \"command\" in the config file (`hv config` shows where).\n", command[0])
		}
		return 1
	}

	if *detached {
		_ = c.Close()
		fmt.Printf("%s\t%s\n", info.ID, info.Name)
		return 0
	}
	return attachTo(c, info.ID)
}

// ---------------------------------------------------------------------------
// hv attach
// ---------------------------------------------------------------------------

// runAttach implements `hv attach [name-or-id]`.
//
// With no argument it attaches to the only session. With several it opens the
// Console, which is the picker, when there is a terminal to draw it on; a
// script gets the list and exit 1 instead, because guessing which of several
// live agents it meant is worse than asking (attach.go, attachTarget).
func runAttach(args []string) int {
	fs := newFlagSet("attach")
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c, err := dialConsole(ctx, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: no daemon is running (start one with `hv new`): %v\n", err)
		return 1
	}
	list, err := c.ListSessions(ctx)
	if err != nil {
		_ = c.Close()
		fmt.Fprintf(os.Stderr, "hv: list sessions: %v\n", err)
		return 1
	}
	want := ""
	if len(pos) > 0 {
		want = pos[0]
	}
	id, err := attachTarget(list, want, interactive())
	if err != nil {
		_ = c.Close()
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		if len(list) > 0 {
			printSessions(os.Stderr, list)
		}
		return 1
	}
	return attachTo(c, id)
}

// daemonErrText is a daemon error as a person should read it: the daemon's
// message without its protocol code ("bad_request: ..."), which means
// nothing outside the wire protocol (#109).
func daemonErrText(err error) string {
	var de *daemon.Error
	if errors.As(err, &de) && de.Message != "" {
		return de.Message
	}
	return err.Error()
}

// pickSession resolves a user-typed session reference.
//
// Exact ID first, then exact name, then unique prefix of either. A prefix that
// matches two sessions is an error, never a coin flip: the two candidates are
// somebody's two live agents.
func pickSession(list []daemon.SessionInfo, want string) (string, error) {
	if len(list) == 0 {
		if want != "" {
			return "", fmt.Errorf("no session matches %q: the daemon has no sessions", want)
		}
		return "", errors.New("no sessions")
	}
	if want == "" {
		if len(list) == 1 {
			return list[0].ID, nil
		}
		return "", fmt.Errorf("%d sessions — name one", len(list))
	}
	for _, s := range list {
		if s.ID == want || s.Name == want {
			return s.ID, nil
		}
	}
	var hits []daemon.SessionInfo
	for _, s := range list {
		if strings.HasPrefix(s.ID, want) || strings.HasPrefix(s.Name, want) {
			hits = append(hits, s)
		}
	}
	switch len(hits) {
	case 0:
		return "", fmt.Errorf("no session matches %q", want)
	case 1:
		return hits[0].ID, nil
	default:
		return "", fmt.Errorf("%q matches %d sessions — be more specific", want, len(hits))
	}
}

// ---------------------------------------------------------------------------
// hv ls
// ---------------------------------------------------------------------------

// runLs implements `hv ls`. It deliberately does NOT start a daemon: "what is
// running?" must be answerable without changing what is running.
func runLs(args []string) int {
	fs := newFlagSet("ls")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := dialDaemon(ctx)
	if err != nil {
		// Only a daemon that genuinely is not there is "not running". Any
		// other failure — a pipe we refuse to trust, a permission problem — is
		// reported as itself: reporting it as "no daemon" sent me hunting a
		// missing process when the real message was right there.
		if errors.Is(err, daemon.ErrNotRunning) {
			fmt.Println("no hv daemon running")
			return 0
		}
		fmt.Fprintf(os.Stderr, "hv: cannot reach the daemon: %v\n", err)
		return 1
	}
	defer c.Close()
	list, err := c.ListSessions(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: list sessions: %v\n", err)
		return 1
	}
	if len(list) == 0 {
		fmt.Println("no sessions")
		return 0
	}
	printSessions(os.Stdout, list)
	return 0
}

func printSessions(w *os.File, list []daemon.SessionInfo) {
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tPANES\tATTACHED\tSTATUS\tCWD")
	for _, s := range list {
		cwd := s.CWD
		if cwd == "" && len(s.Panes) > 0 {
			cwd = s.Panes[0].CWD
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\t%s\n", s.Name, s.ID, len(s.Panes), s.Attached, sessionStatus(s), cwd)
	}
	_ = tw.Flush()
}

// sessionStatus is `hv ls`'s STATUS column: whether the session's agent (its
// first pane) is running, and if it ended, how — "finished: exit 0",
// "failed: exit 3", "failed: signal: killed".
func sessionStatus(s daemon.SessionInfo) string {
	if len(s.Panes) == 0 {
		return "no pane"
	}
	p := s.Panes[0]
	if !p.Exited {
		return "running"
	}
	_, summary := agentapi.ExitOutcome(p.ExitCode, p.ExitErr)
	return summary
}

// ---------------------------------------------------------------------------
// hv kill
// ---------------------------------------------------------------------------

// runKill implements `hv kill <name-or-id>...`.
//
// It takes an explicit target and has no "all" flag. Killing a session kills
// live coding agents mid-task; that is not a thing to make convenient.
func runKill(args []string) int {
	fs := newFlagSet("kill")
	force := fs.Bool("f", false, "kill panes that do not exit on request")
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(os.Stderr, "hv: kill needs a session name or id")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := dialDaemon(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: no daemon is running: %v\n", err)
		return 1
	}
	defer c.Close()
	list, err := c.ListSessions(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: list sessions: %v\n", err)
		return 1
	}
	rc := 0
	for _, want := range pos {
		id, err := pickSession(list, want)
		if err != nil {
			// Not found (or ambiguous) is exit 3, as the CLI's exit table
			// says; a kill that failed outranks it.
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			if rc == 0 {
				rc = exitNotFound
			}
			continue
		}
		if err := c.KillSession(ctx, id, *force); err != nil {
			fmt.Fprintf(os.Stderr, "hv: kill %s: %s\n", want, daemonErrText(err))
			rc = 1
			continue
		}
		fmt.Printf("killed %s\n", want)
		keptWorktreeNote(list, id)
	}
	return rc
}

// ---------------------------------------------------------------------------
// shared
// ---------------------------------------------------------------------------

// terminalSize is the session's initial grid.
//
// Best effort on purpose: the Console reports its true viewport to the Manager
// the moment it attaches, so an initial guess that is wrong costs one resize,
// and a zero here means "the daemon's documented default" rather than a
// zero-sized session.
func terminalSize(cols, rows int) (int, int) {
	// Ask the terminal first. COLUMNS and LINES are shell variables that most
	// shells do not export and PowerShell does not set at all, so on Windows
	// every new pane used to start at the 80x24 fallback and the agent drew its
	// first screen for a window it was not in.
	if cols <= 0 || rows <= 0 {
		for _, f := range []*os.File{os.Stdout, os.Stderr, os.Stdin} {
			if w, h, err := term.GetSize(f.Fd()); err == nil && w > 0 && h > 0 {
				if cols <= 0 {
					cols = w
				}
				if rows <= 0 {
					rows = h
				}
				break
			}
		}
	}
	if cols <= 0 {
		cols = envInt("COLUMNS")
	}
	if rows <= 0 {
		rows = envInt("LINES")
	}
	return cols, rows
}

func envInt(key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// ---------------------------------------------------------------------------
// hv kill-daemon
// ---------------------------------------------------------------------------

// runKillDaemon implements `hv kill-daemon`.
//
// Without -f the daemon REFUSES while any session is alive, and that refusal is
// the feature: the daemon is autostarted behind the user's back, so the command
// that stops it must not be able to take a working agent with it by accident.
func runKillDaemon(args []string) int {
	fs := newFlagSet("kill-daemon")
	force := fs.Bool("f", false, "stop even with sessions still alive (kills their panes)")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := dialDaemon(ctx)
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			fmt.Println("no hv daemon running")
			return 0
		}
		fmt.Fprintf(os.Stderr, "hv: cannot reach the daemon: %v\n", err)
		return 1
	}
	defer c.Close()
	// Written from here as well as by the daemon, because the daemon being
	// stopped may be a build from before it kept a roster at all.
	saved := 0
	if *force {
		saved = saveRoster(ctx, c)
	}
	if err := c.Shutdown(ctx, *force); err != nil {
		fmt.Fprintf(os.Stderr, "hv: %s\n", daemonErrText(err))
		return 1
	}
	fmt.Println("daemon stopping")
	if saved > 0 {
		fmt.Printf("%d agent(s) were stopped with it. `hv restore` brings them back.\n", saved)
	}
	return 0
}

// saveRoster records the agents a daemon is running, just before it is told to
// stop. It returns how many there were.
func saveRoster(ctx context.Context, c *daemon.Client) int {
	list, err := c.ListSessions(ctx)
	if err != nil {
		return 0
	}
	agents := roster.FromDaemon(list)
	if err := roster.Save(agents); err != nil {
		fmt.Fprintf(os.Stderr, "hv: could not save the agent list: %v\n", err)
		return 0
	}
	return len(agents)
}

// runRestart implements `hv restart`: stop the daemon, start the one this
// binary is, and bring every agent back.
//
// It is what `hv upgrade` cannot be on Windows. Nothing survives the restart
// in memory — the agent processes are stopped and started — but Claude Code
// keeps each conversation on disk, so every agent comes back in its folder
// with its conversation continued. Work an agent was in the middle of is
// interrupted, and the command says so before it does anything.
func runRestart(args []string) int {
	fs := newFlagSet("restart")
	yes := fs.Bool("y", false, "do not ask before interrupting agents that are running")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := dialDaemon(ctx)
	switch {
	case errors.Is(err, daemon.ErrNotRunning):
	case err != nil:
		fmt.Fprintf(os.Stderr, "hv: cannot reach the daemon: %v\n", err)
		return 1
	default:
		list, _ := c.ListSessions(ctx)
		if n := len(roster.FromDaemon(list)); n > 0 && !*yes {
			fmt.Printf("This stops %d agent(s) and starts them again. Each conversation continues where its agent supports that,\n", n)
			fmt.Print("but anything an agent is doing right now is interrupted. Go ahead? [y/N] ")
			var answer string
			_, _ = fmt.Scanln(&answer)
			if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
				_ = c.Close()
				fmt.Println("left everything as it was")
				return 0
			}
		}
		saveRoster(ctx, c)
		err := c.Shutdown(ctx, true)
		_ = c.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		// Wait for it to be gone: starting the new one while the old still
		// holds the endpoint would just reconnect to the old one.
		gone := false
		for i := 0; i < 150 && !gone; i++ {
			time.Sleep(100 * time.Millisecond)
			probe, err := daemon.Dial(ctx, daemon.ClientOptions{Name: clientName()})
			if err != nil {
				gone = true
				break
			}
			_ = probe.Close()
		}
		if !gone {
			fmt.Fprintln(os.Stderr, "hv: the old daemon did not stop; nothing was restarted. `hv restore` brings the agents back once it has.")
			return 1
		}
	}
	return runRestore(nil)
}
