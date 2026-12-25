// Command hv is a terminal hypervisor for coding agents: one console for every
// agent on the machine, ranked by which of them is waiting on you, running in
// daemon-owned panes that outlive the window.
//
//	hv                      the console (needs a terminal)
//	hv -once                print the ranked Inbox once and exit
//	hv -json                print the ranked Inbox as JSON and exit
//	hv hooks install        teach Claude Code to report its state to hv
//	hv hooks status|diff|uninstall
//	hv new [-- cmd...]      start a daemon-owned session and attach to it
//	hv ls                   list daemon-owned sessions
//	hv attach [name|id]     attach the Console to one
//	hv kill <name|id>...    end one
//	hv daemon               run the pane daemon in the foreground
//	hv kill-daemon          stop the daemon (refuses while sessions live)
//	hv upgrade              reload the daemon's code WITHOUT restarting its agents
//	hv keep-awake [off|on|agents]
//	                        hold off sleep while agents work
//	hv agent-hook ...       invoked BY Claude Code; not for humans
//
// -once and -json are not conveniences. They are how hv is tested and scripted
// without a TTY, and -json is the seam other tools (and other agents) read.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/actions"
	"github.com/Dukotah/hv/internal/awake"
	"github.com/Dukotah/hv/internal/buildinfo"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/hook"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/remote"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/ui"
	"github.com/Dukotah/hv/internal/worktree"
)

func main() {
	// Subcommands are dispatched before flag parsing: agent-hook is invoked by
	// Claude Code with its own flags and must never be confused with ours.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "agent-hook":
			os.Exit(runAgentHook(os.Args[2:]))
		case "hooks":
			os.Exit(runHooks(os.Args[2:]))
		case "keep-awake":
			os.Exit(runKeepAwake(os.Args[2:]))
		case "daemon":
			os.Exit(runDaemon(os.Args[2:]))
		case "new":
			os.Exit(runNew(os.Args[2:]))
		case "attach":
			os.Exit(runAttach(os.Args[2:]))
		case "ls":
			os.Exit(runLs(os.Args[2:]))
		case "kill":
			os.Exit(runKill(os.Args[2:]))
		case "kill-daemon":
			os.Exit(runKillDaemon(os.Args[2:]))
		case "upgrade":
			os.Exit(runDaemonUpgrade(os.Args[2:]))
		case "restart":
			os.Exit(runRestart(os.Args[2:]))
		case "restore":
			os.Exit(runRestore(os.Args[2:]))
		case "open":
			os.Exit(runOpen(os.Args[2:]))
		case "config":
			os.Exit(runConfig(os.Args[2:]))
		case "doctor":
			os.Exit(runDoctor(os.Args[2:]))
		case "version", "--version", "-version", "-v":
			os.Exit(runVersion(os.Args[2:]))
		case "status":
			os.Exit(runStatus(os.Args[2:]))
		case "peek":
			os.Exit(runPeek(os.Args[2:]))
		case "send":
			os.Exit(runSend(os.Args[2:]))
		case "wait":
			os.Exit(runWait(os.Args[2:]))
		case "queue":
			os.Exit(runQueue(os.Args[2:]))
		case "usage":
			os.Exit(runUsage(os.Args[2:]))
		case "overseer":
			os.Exit(runOverseer(os.Args[2:]))
		case "overseer-gate":
			os.Exit(runOverseerGate(os.Stdin, os.Stdout, overseerMode(), overseerMayTouch))
		case "mcp":
			os.Exit(runMCP(os.Args[2:]))
		case "completion":
			os.Exit(runCompletion(os.Args[2:]))
		case "worktree":
			os.Exit(runWorktree(os.Args[2:]))
		case "ack":
			os.Exit(runAck(os.Args[2:]))
		case "snooze":
			os.Exit(runSnooze(os.Args[2:]))
		case "unsnooze":
			os.Exit(runUnsnooze(os.Args[2:]))
		case "help", "-h", "--help", "-help":
			usage(os.Stdout)
			os.Exit(0)
		}
	}
	flag.Usage = func() { usage(os.Stderr) }

	var (
		once    = flag.Bool("once", false, "print the ranked Inbox once and exit")
		asJSON  = flag.Bool("json", false, "print the ranked Inbox as JSON and exit")
		poll    = flag.Int("poll", 2, "console refresh interval in seconds")
		timeout = flag.Duration("timeout", 10*time.Second, "budget for one discovery scan")
	)
	flag.Parse()

	// The session Manager is made BEFORE the sources, because one of them reads
	// agent screens through it.
	//
	// Plain `hv` is a client of the daemon, exactly as `hv new` and `hv attach`
	// are, and starts one if none is up. It used to make a private in-process
	// Manager instead, which gave the same program two different behaviours
	// behind one name: an agent started with `n` in the Console died when the
	// window closed, an agent started with `hv new` did not, and the Console
	// could not open the second kind at all. One home for every agent hv owns
	// is the whole product. The in-process Manager remains as the fallback for
	// a machine where the daemon cannot start, and says so.
	var (
		screens session.Manager
		cfg     = loadConfig()
		uiOpts  = ui.Options{
			Runner: actions.NewCLIRunner(), PollSeconds: *poll,
			ProjectRoots: cfg.Roots(), PaneCommand: cfg.PaneCommand(),
		}
	)
	if *once || *asJSON {
		var release func()
		screens, release = daemonScreens()
		defer release()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		c, err := dialConsole(ctx, true)
		cancel()
		if err == nil {
			// Never slog.Default(): that is stderr, which is the Console's own
			// screen. Typing into an exited agent printed a WARN per keystroke
			// straight over the frame.
			logger, _, closeLog := consoleLogger()
			defer closeLog()
			uiOpts.Logger = logger
			rm := remote.New(c, remote.Options{Name: clientName(), Logger: logger})
			defer func() { _ = rm.Close(); _ = c.Close() }()
			screens, uiOpts.Manager, uiOpts.Client = rm, rm, clientName()
			uiOpts.StartOverseer = consoleOverseer(c)
		} else {
			fmt.Fprintf(os.Stderr, "hv: no daemon (%v); agents started here will stop when this window closes\n", err)
			logger, _, closeLog := consoleLogger()
			defer closeLog()
			uiOpts.Logger = logger
			local := session.New()
			defer shutdownManager(local)
			screens, uiOpts.Manager = local, local
		}
	}

	srcs, warn := sources(screens)
	// A missing source degrades the fleet, it never blanks it: report and carry on.
	for _, w := range warn {
		fmt.Fprintf(os.Stderr, "hv: %v\n", w)
	}
	if len(srcs) == 0 {
		fmt.Fprintln(os.Stderr, "hv: no usable discovery source on this platform")
		os.Exit(1)
	}

	if *once || *asJSON {
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		defer cancel()
		items, err := scan(ctx, srcs)
		if err != nil {
			// Partial results are still worth printing — that is the Source contract.
			fmt.Fprintf(os.Stderr, "hv: scan incomplete: %v\n", err)
		}
		nameOwned(ctx, items, screens)
		items = applyAsideReadOnly(items, time.Now()) // aside.go
		if *asJSON {
			if err := emitJSON(items); err != nil {
				fatal(err)
			}
			return
		}
		emitText(items)
		return
	}

	uiOpts.Sources = srcs
	uiOpts.Usage = readUsage
	uiOpts.Notice = staleDaemonNotice
	if uiOpts.Manager != nil {
		// Read after the daemon is up: starting one is what moves the last
		// run's agents into this list.
		uiOpts.Lost = roster.Lost()
	}
	if err := ui.Run(uiOpts); err != nil {
		fatal(err)
	}
}

// sources builds the discovery chain, in merge order: the Claude Code daemon listing
// first (authoritative for identity, coarse on state), then the process/harness scan
// enriching it (finer state, but it cannot see a background session's identity).
// Returns the sources that work plus a warning per source that does not.
//
// screens, when non-nil, lets the harness source read the screen of every agent
// hv owns a pane for, which is what turns "busy or idle" into "working, waiting
// on you, or done". See paneScreen.
func sources(screens session.Manager) ([]fleet.Source, []error) {
	var (
		srcs []fleet.Source
		warn []error
	)
	srcs = append(srcs, fleet.NewClaudeSource())
	hs, err := fleet.NewHarnessSource()
	if err != nil {
		warn = append(warn, fmt.Errorf("process/harness discovery unavailable, state will be coarse: %w", err))
	} else {
		hs.Screen = paneScreen(screens)
		hs.Roots = paneRoots(screens)
		srcs = append(srcs, hs)
	}
	// The hook source goes LAST so hook-reported state, which comes from a real
	// Claude Code event rather than an inferred one, wins the merge. The state dir
	// is resolved once here and shared, so a changed environment variable cannot
	// make the reader and the installed hooks disagree silently.
	srcs = append(srcs, &hook.Source{Dir: hook.DefaultDir()})
	return srcs, warn
}

// runAgentHook implements `hv agent-hook [flags] <harness> [event] [payload]`. It is
// invoked BY Claude Code, so its contract is unusual and strict:
//
//   - It exits 0 unconditionally. On some events a non-zero hook exit blocks the
//     user's tool call, so hv must never fail an agent because its own bookkeeping
//     broke.
//   - It prints nothing on stdout, which Claude Code parses, and nothing on stderr,
//     which would surface as noise in the user's session.
func runAgentHook(args []string) int {
	fs := flag.NewFlagSet("agent-hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	stateDir := fs.String("state-dir", "", "state directory (default: hv's cache dir)")
	_ = fs.String("marker", "", "version marker written by `hv hooks install`; ignored")
	if err := fs.Parse(args); err != nil {
		return 0
	}
	rest := fs.Args()
	var harness, event string
	if len(rest) > 0 {
		harness = rest[0]
	}
	if len(rest) > 1 {
		event = rest[1]
	}
	if len(rest) > 2 {
		_ = hook.Handle(harness, event, []byte(rest[2]), *stateDir)
		return 0
	}
	_ = hook.HandleStdin(harness, event, os.Stdin, *stateDir)
	return 0
}

// runHooks implements `hv hooks install|uninstall|status|diff`.
//
// install and uninstall are the ONLY paths in hv that write to the user's harness
// configuration, and they stay behind this explicit subcommand. Nothing else — no
// startup check, no console action — may call them.
// splitHooksArgs separates the `hooks` subcommand from its flags.
//
// This exists because of a bug that was live for one commit and wrote to the real
// ~/.claude/settings.json during testing. Go's flag package stops parsing at the
// first non-flag argument, so in `hv hooks status -path /tmp/x` the -path was never
// parsed and the default path — the user's actual settings file — was used instead.
// A flag that is silently ignored is bad; one that is silently ignored while the
// fallback edits the user's live harness configuration is dangerous.
//
// So the subcommand is taken off the front BEFORE flags are parsed, and both
// orderings work: `hooks status -path X` and `hooks -path X status`.
func splitHooksArgs(args []string) (sub string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// resolveSettingsPath returns the settings file to act on. An empty flag means the
// user's own Claude Code settings, which is why this is kept separate and tested.
func resolveSettingsPath(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot locate your home directory: %w", err)
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

func runHooks(args []string) int {
	sub, rest := splitHooksArgs(args)
	fs := flag.NewFlagSet("hooks", flag.ContinueOnError)
	path := fs.String("path", "", "settings file to edit (default: ~/.claude/settings.json)")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if sub == "" {
		if fs.NArg() > 0 {
			sub = fs.Arg(0)
		} else {
			sub = "status"
		}
	}

	settings, err := resolveSettingsPath(*path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
		return 1
	}
	in := hook.Installer{Dir: hook.DefaultDir()}

	switch sub {
	case "install":
		if err := in.Install(settings); err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		fmt.Printf("installed hv hooks into %s\n", settings)
		fmt.Println("restart a Claude Code session for them to take effect")
		return 0
	case "uninstall":
		if err := in.Uninstall(settings); err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		fmt.Printf("removed hv hooks from %s\n", settings)
		return 0
	case "status":
		installed, current, err := in.Status(settings)
		if err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		switch {
		case !installed:
			fmt.Println("not installed — run `hv hooks install`")
			return 1
		case !current:
			fmt.Println("installed, but out of date — run `hv hooks install` again")
			fmt.Println("(this also happens if hv's state directory moved since install)")
			return 1
		default:
			fmt.Println("installed and current")
			return 0
		}
	case "diff":
		cur, next, err := in.Preview(settings)
		if err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		if bytes.Equal(cur, next) {
			fmt.Println("no change")
			return 0
		}
		fmt.Printf("--- %s (current)\n+++ %s (proposed)\n%s\n", settings, settings, next)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "hv: unknown hooks subcommand %q (want install, uninstall, status or diff)\n", sub)
		return 2
	}
}

// scan runs every source, merges, annotates with tmux targets, and ranks. It returns
// the ranked Inbox together with a joined error describing whatever failed, so a
// caller can print both.
func scan(ctx context.Context, srcs []fleet.Source) ([]rank.Item, error) {
	var (
		results [][]fleet.Session
		errs    []error
	)
	for _, s := range srcs {
		got, err := s.Scan(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.Name(), err))
		}
		if len(got) > 0 {
			results = append(results, got)
		}
	}
	merged := fleet.QualifyPIDs(fleet.MergeAll(results...))

	// tmux is optional: no server is not an error, it just means no session is jumpable.
	tm := &fleet.Tmux{}
	if annotated, err := tm.Annotate(ctx, merged); err != nil {
		errs = append(errs, fmt.Errorf("tmux: %w", err))
	} else {
		merged = annotated
	}

	return rank.Inbox(merged, time.Now()), errors.Join(errs...)
}

// nameOwned gives every agent in an hv pane its hv name, as the Console and
// `hv status` do. The scan can only offer the title Claude Code gave the
// conversation, which is not a name any other hv command accepts. Matched by
// the pane's process id, as paneScreen is. A Manager that cannot answer leaves
// the names as they were.
func nameOwned(ctx context.Context, items []rank.Item, mgr session.Manager) {
	if mgr == nil {
		return
	}
	list, err := mgr.List(ctx)
	if err != nil {
		return
	}
	names := map[int]string{}
	for _, in := range list {
		for _, p := range in.Panes {
			if p.Pid > 0 && !p.Exited && in.Name != "" {
				names[p.Pid] = in.Name
			}
		}
	}
	for i := range items {
		if n, ok := names[items[i].Session.PID]; ok {
			items[i].Session.Name = n
		}
	}
}

type jsonItem struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Bucket     string `json:"bucket"`
	State      string `json:"state"`
	Why        string `json:"why"`
	CWD        string `json:"cwd"`
	Kind       string `json:"kind"`
	Harness    string `json:"harness,omitempty"`
	PID        int    `json:"pid,omitempty"`
	Attachable bool   `json:"attachable"`
	TmuxTarget string `json:"tmuxTarget,omitempty"`
	InInbox    bool   `json:"inInbox"`
	// LastChange is when the session entered its state, and SinceSeconds how
	// long ago that was. A one-shot scan has no earlier scan to compare with,
	// so both are present only when a source knew (a hook's event time).
	LastChange   time.Time `json:"lastChange,omitzero"`
	SinceSeconds *int64    `json:"sinceSeconds,omitempty"`
	// Worktree is the git worktree hv made for the session, when its cwd is
	// in one (`hv new -worktree`).
	Worktree *worktree.Worktree `json:"worktree,omitempty"`
	// Aside is present when the agent is set aside (`hv ack`, `hv snooze`,
	// m/z/Z in the Console); its bucket is then "set aside".
	Aside *jsonAside `json:"aside,omitempty"`
}

// jsonAside is an agent's ack or snooze in `hv -json`.
type jsonAside struct {
	Kind string `json:"kind"` // "ack" or "snooze"
	// State is the state it was set aside in; a change from it ends the mark.
	State string    `json:"state"`
	At    time.Time `json:"at"`
	// Until is when a snooze ends; absent for an ack.
	Until time.Time `json:"until,omitzero"`
}

func emitJSON(items []rank.Item) error {
	now := time.Now()
	out := make([]jsonItem, 0, len(items))
	for _, it := range items {
		s := it.Session
		ji := jsonItem{
			ID: s.ID, Name: s.Name, Bucket: string(it.Bucket), State: string(s.State),
			Why: it.Why, CWD: s.CWD, Kind: string(s.Kind), Harness: s.Harness, PID: s.PID,
			Attachable: s.Attachable, TmuxTarget: s.TmuxTarget, InInbox: s.InInbox(),
		}
		ji.LastChange, ji.SinceSeconds = sinceFields(s.LastChange, now)
		if w, ok := worktree.Of(s.CWD); ok {
			ji.Worktree = &w
		}
		if a := it.Aside; a != nil {
			ji.Aside = &jsonAside{Kind: string(a.Kind), State: string(a.State), At: a.At.UTC()}
			if !a.Until.IsZero() {
				ji.Aside.Until = a.Until.UTC()
			}
		}
		out = append(out, ji)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// sinceFields renders a state's start for JSON: the time, and whole seconds
// since it (never negative). Both absent when the start is unknown.
func sinceFields(t, now time.Time) (time.Time, *int64) {
	if t.IsZero() {
		return time.Time{}, nil
	}
	secs := int64(now.Sub(t) / time.Second)
	if secs < 0 {
		secs = 0
	}
	return t.UTC(), &secs
}

// nameBudget caps the Name column in -once output. `claude --bg "<prompt>"` names a
// session after its whole prompt, which was observed live at 140 characters, so an
// uncapped column destroys the table. -json is deliberately NOT truncated: a machine
// consumer wants the real name.
const nameBudget = 40

func emitText(items []rank.Item) {
	counts := rank.Counts(items)
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	var bucket rank.Bucket
	for _, it := range items {
		if it.Bucket != bucket {
			bucket = it.Bucket
			fmt.Fprintf(w, "\n%s (%d)\t\t\t\n", bucket, counts[bucket])
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n",
			it.Session.ID, ui.Truncate(it.Session.Name, nameBudget), it.Session.State, it.Why)
	}
	_ = w.Flush()
	if len(items) == 0 {
		fmt.Println("no agent sessions found")
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "hv: %v\n", err)
	os.Exit(1)
}

// runKeepAwake implements `hv keep-awake [off|on|agents]`.
//
// This is the one feature the mature alternative structurally cannot do here. TUIOS
// holds sleep off with systemd-inhibit, which from inside WSL cannot reach Windows
// power management at all — so it cannot stop this machine suspending while agents
// work. hv therefore treats a hold it cannot really take as a DEGRADED result and
// says so, exiting 3 with the limitation and the fix, rather than reporting a
// success the machine will not honour.
func runKeepAwake(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runKeepAwakeWith(ctx, args, os.Stdout, os.Stderr, awake.New, awake.StatePath())
}

func runKeepAwakeWith(
	ctx context.Context,
	args []string,
	out, errOut io.Writer,
	newInh func(awake.Config) awake.Inhibitor,
	statePath string,
) int {
	fs := flag.NewFlagSet("keep-awake", flag.ContinueOnError)
	fs.SetOutput(errOut)
	reason := fs.String("reason", "hv: agents are working", "reason recorded with the hold")
	helper := fs.String("helper", "", "path to the Windows-side helper (also $"+awake.HelperEnv+")")
	allowWSL := fs.Bool("allow-linux-under-wsl", false,
		"take a Linux-side hold even under WSL, where it cannot stop Windows sleeping")
	// The mode is positional, so split it off before parsing: Go's flag package stops
	// at the first non-flag argument, and silently ignoring a flag here would mean
	// taking a hold the user did not ask for. cmd/hv has a regression test for the
	// same mistake in `hooks`.
	var mode string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		mode, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if mode == "" && fs.NArg() > 0 {
		mode = fs.Arg(0)
	}

	cfg := awake.Config{Reason: *reason, HelperPath: *helper, AllowLinuxUnderWSL: *allowWSL}

	// No mode: report, change nothing, take no hold, write no state file.
	if mode == "" {
		mgr := awake.NewManager(newInh(cfg))
		defer func() { _ = mgr.Close() }()
		fmt.Fprintln(out, mgr.Status().Line())
		fmt.Fprintln(out, awake.Describe(cfg))
		if !awake.AvailableFor(cfg) {
			fmt.Fprintln(out, "note: no hold can be taken in this environment as configured")
		}
		ms := make([]string, 0, len(awake.Modes()))
		for _, m := range awake.Modes() {
			ms = append(ms, string(m))
		}
		fmt.Fprintln(out, "modes: "+strings.Join(ms, ", "))
		return 0
	}

	m, err := awake.ParseMode(mode)
	if err != nil {
		fmt.Fprintf(errOut, "hv: %v\n", err)
		return 2
	}
	mgr := awake.NewManager(newInh(cfg), awake.WithStateFile(statePath))
	defer func() { _ = mgr.Close() }()

	// SetMode records the choice even when the mechanism fails, so the user's
	// selection is never silently reverted; the error describes the mechanism.
	err = mgr.SetMode(m)
	fmt.Fprintln(out, mgr.Status().Line())
	if d, ok := awake.Degraded(err); ok {
		fmt.Fprintln(out, d.Limitation)
		fmt.Fprintln(out, "fix: "+d.Fix)
		return 3
	}
	if err != nil {
		fmt.Fprintf(errOut, "hv: %v\n", err)
		return 1
	}
	// The process that acquired the hold must outlive its initial status line.
	// Check for drift if a child-process inhibitor exits under us.
	if m == awake.ModeOn {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return 0
			case <-ticker.C:
				mgr.Status()
			}
		}
	}
	return 0
}

// shutdownManager ends every session and THEN closes the Manager.
//
// The order is not cosmetic. session.Mux.Close deliberately does not kill panes —
// a pane outliving its clients is the whole point of a multiplexer — so closing
// without killing leaks a child process and a publisher goroutine per pane. And
// because panes are children of THIS process, "outlives its clients" means its
// clients, not this process: a cmd/hv that simply exits abandons live agents.
func shutdownManager(m *session.Mux) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	infos, err := m.List(ctx)
	if err == nil {
		for _, in := range infos {
			if err := m.Kill(ctx, in.ID); err != nil {
				fmt.Fprintf(os.Stderr, "hv: killing session %s: %v\n", in.ID, err)
			}
		}
	}
	if err := m.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "hv: closing session manager: %v\n", err)
	}
}

// runDaemon implements `hv daemon`: the pane server, in the foreground.
//
// Panes are children of this process, so stopping the daemon stops the agents in
// it. That is why shutdown kills sessions explicitly rather than exiting and
// orphaning them — an abandoned agent still holding a PTY is worse than one that
// was shut down on purpose.
func runDaemon(args []string) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	verbose := fs.Bool("v", false, "log at debug level")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	endpoint, err := daemon.DefaultEndpoint()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: no control endpoint: %v\n", err)
		return 1
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	// NewDaemonManager, not New: if this image was exec'd by `hv upgrade` it
	// inherits the previous image's panes and adopts them here. With no
	// handoff it is an ordinary empty Mux, which is the normal start.
	mgr, adopted, adoptErr := session.NewDaemonManager()
	if adoptErr != nil {
		// A failed adoption is NOT fatal: the daemon still serves, it just
		// serves nothing it inherited. Dying here would strand the panes with
		// no owner at all, which is strictly worse.
		log.Error("hv daemon: could not adopt the previous image's panes", "err", adoptErr)
	}
	if adopted.Adopted {
		log.Info("hv daemon: adopted the previous image's work",
			"sessions", adopted.Sessions, "panes", adopted.Panes, "dead", adopted.Dead)
		for _, p := range adopted.Problems {
			log.Warn("hv daemon: adoption problem", "detail", p)
		}
	}

	// Manager is what makes this a pane server rather than a bare protocol
	// endpoint: NewServer registers the session handlers from it. Omitting it
	// yields a daemon that answers hello and ping and serves no panes at all.
	// Upgrader is what makes `hv upgrade` possible; without it that verb
	// refuses honestly rather than appearing to work.
	srv := daemon.NewServer(daemon.ServerOptions{
		Transport: daemon.DefaultTransport(),
		Endpoint:  endpoint,
		Logger:    log,
		Version:   buildinfo.String(),
		Manager:   mgr,
		Upgrader:  daemon.NewUpgrader(daemon.UpgradeConfig{Source: mgr}),
	})

	// Signals shut the daemon down the same way a quit does, so agents are never
	// left orphaned by a ctrl-c.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Remember what is running, so a daemon that dies with agents in it can
	// offer them back. An image that adopted its predecessor's panes lost
	// nothing, so it has nothing to move aside.
	if !adopted.Adopted {
		if n, err := roster.Rotate(); err != nil {
			log.Warn("hv daemon: could not keep the last run's agent list", "err", err)
		} else if n > 0 {
			log.Info("hv daemon: agents were running when hv last stopped; `hv restore` brings them back", "agents", n)
		}
	}
	rosterCtx, stopRoster := context.WithCancel(context.Background())
	rosterDone := make(chan struct{})
	go func() {
		defer close(rosterDone)
		roster.Watch(rosterCtx, mgr, 2*time.Second, func(err error) {
			log.Debug("hv daemon: could not save the agent list", "err", err)
		})
	}()

	// Tell the user when an agent starts waiting, while no Console is open to
	// do it (see notifier.go).
	notifyCtx, stopNotify := context.WithCancel(context.Background())
	notifyDone := make(chan struct{})
	go func() {
		defer close(notifyDone)
		runDaemonNotifier(notifyCtx, srv, endpoint, log)
	}()

	fmt.Printf("hv daemon listening on %s\n", endpoint)
	serveErr := srv.Serve(ctx)
	stopNotify()
	<-notifyDone
	// Before anything is shut down: a roster emptied by our own shutdown would
	// say nothing was running.
	stopRoster()
	<-rosterDone

	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		fmt.Fprintf(os.Stderr, "hv: daemon shutdown: %v\n", err)
	}
	shutdownManager(mgr)

	if serveErr != nil && !errors.Is(serveErr, context.Canceled) {
		fmt.Fprintf(os.Stderr, "hv: %v\n", serveErr)
		return 1
	}
	return 0
}
