package main

// This file is hv's agent API on the command line: `hv status`, `hv peek`,
// `hv send` and `hv wait` — what a script or an orchestrating agent needs to
// drive a fleet of agents without a terminal. The logic lives in
// internal/agentapi, shared with `hv mcp`; this file is flags, output and
// exit codes. docs/AGENT-API.md is the contract.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/awake"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/hook"
	"github.com/Dukotah/hv/internal/respond"
	"github.com/Dukotah/hv/internal/ui"
	"tuios.dev/harness"
)

// Exit codes shared by status, peek, send and wait. Documented in
// docs/AGENT-API.md; changing one is a breaking change for every script.
const (
	exitOK       = 0
	exitError    = 1 // anything else: the daemon unreachable, a failed write
	exitUsage    = 2
	exitNotFound = 3 // no such agent, an ambiguous name, or no daemon running
	exitRefused  = 4 // send: the agent is not in a state where typing is safe
	exitTimeout  = 5 // wait: the condition did not hold in time
)

// openAPI connects to the RUNNING daemon. It never starts one: every command
// in this file only reads, or types into an agent that must already exist.
func openAPI(ctx context.Context) (*agentapi.API, func(), error) {
	c, err := dialDaemon(ctx)
	if err != nil {
		return nil, func() {}, err
	}
	return newAPI(c), func() { _ = c.Close() }, nil
}

// loadRegistry loads the harness manifests once per process; `hv mcp` opens an
// API per tool call and must not re-read (and re-report) them every time.
var loadRegistry = sync.OnceValue(func() *harness.Registry {
	reg, err := agentapi.LoadRegistry()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
	}
	return reg
})

func newAPI(c *daemon.Client) *agentapi.API {
	cfg := loadConfig()
	return &agentapi.API{
		Conn:           c,
		Registry:       loadRegistry(),
		Hooks:          hookReports,
		DefaultCommand: cfg.PaneCommand(),
		WorktreeDir:    cfg.WorktreeDir,
		Queue:          &respond.Queue{},
	}
}

// hookReports is what `hv hooks install` makes Claude Code report, read the way
// `hv -json` reads it.
func hookReports(ctx context.Context) []fleet.Session {
	got, _ := (&hook.Source{Dir: hook.DefaultDir()}).Scan(ctx)
	return got
}

// exitFor maps an error onto the documented exit codes and prints it.
func exitFor(err error) int {
	if err == nil {
		return exitOK
	}
	fmt.Fprintf(os.Stderr, "hv: %v\n", err)
	switch {
	case errors.Is(err, daemon.ErrNotRunning), errors.Is(err, agentapi.ErrNotFound), errors.Is(err, agentapi.ErrAmbiguous):
		return exitNotFound
	case errors.Is(err, agentapi.ErrRefused):
		return exitRefused
	case errors.Is(err, agentapi.ErrTimeout):
		return exitTimeout
	case errors.Is(err, agentapi.ErrBadInput):
		return exitUsage
	}
	return exitError
}

// noDaemon wraps ErrNotRunning with what it means for the command at hand.
func noDaemon(err error, what string) error {
	if errors.Is(err, daemon.ErrNotRunning) {
		return fmt.Errorf("no hv daemon is running, so there is %s: %w", what, err)
	}
	return fmt.Errorf("cannot reach the daemon: %w", err)
}

// parseInterleaved parses flags that may come before, between or after the
// positional arguments (`hv peek api -lines 5`), which Go's flag package does
// not do on its own: it stops at the first non-flag. Everything after a bare
// "--" is positional, flag-looking or not.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var tail []string
	for i, a := range args {
		if a == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
	return append(pos, tail...), nil
}

// parseOrExit is parseInterleaved with parseFlags' exit convention.
func parseOrExit(fs *flag.FlagSet, args []string) ([]string, int, bool) {
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return nil, flagError(fs, err), true
	}
	return pos, 0, false
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// signalContext is ctx cancelled by ctrl-c, so a long wait ends cleanly.
func signalContext() (context.Context, func()) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// ---------------------------------------------------------------------------
// hv status
// ---------------------------------------------------------------------------

// keepAwakeDoc is the optional keepAwake field on `hv status -json`.
// Wanted and Held are separate so a consumer can detect a lost hold without
// parsing Line.
type keepAwakeDoc struct {
	Mode     string `json:"mode"`
	Held     bool   `json:"held"`
	Wanted   bool   `json:"wanted"`
	Degraded bool   `json:"degraded"`
	Line     string `json:"line"`
}

func keepAwakeStatus(s awake.Status) keepAwakeDoc {
	return keepAwakeDoc{
		Mode: string(s.Mode), Held: s.Held, Wanted: s.Wanted, Degraded: s.Degraded, Line: s.Line(),
	}
}

func readKeepAwakeStatus(path string) keepAwakeDoc {
	st, _ := awake.ReadState(path)
	return keepAwakeStatus(st)
}

// statusDoc is `hv status -json`.
type statusDoc struct {
	Schema    int              `json:"schema"`
	Daemon    bool             `json:"daemon"`
	Agents    []agentapi.Agent `json:"agents"`
	KeepAwake *keepAwakeDoc    `json:"keepAwake,omitempty"`
}

// runStatus implements `hv status [-json] [name|id...]`.
func runStatus(args []string) int {
	fs := newFlagSet("status")
	asJSON := fs.Bool("json", false, "print JSON (schema in docs/AGENT-API.md)")
	refs, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	doc := statusDoc{Schema: agentapi.Schema, Agents: []agentapi.Agent{}}
	api, release, err := openAPI(ctx)
	defer release()
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) && len(refs) == 0 {
			if *asJSON {
				_ = writeJSON(os.Stdout, doc)
			} else {
				fmt.Println("no hv daemon running")
			}
			return exitOK
		}
		return exitFor(noDaemon(err, "no such agent"))
	}
	doc.Daemon = true
	if len(refs) == 0 {
		ka := readKeepAwakeStatus(awake.StatePath())
		doc.KeepAwake = &ka
		if doc.Agents, err = api.List(ctx); err != nil {
			return exitFor(err)
		}
	} else {
		for _, ref := range refs {
			ag, err := api.Status(ctx, ref)
			if err != nil {
				return exitFor(err)
			}
			doc.Agents = append(doc.Agents, ag)
		}
	}
	if *asJSON {
		if err := writeJSON(os.Stdout, doc); err != nil {
			return exitFor(err)
		}
		return exitOK
	}
	if len(refs) == 1 {
		printAgent(os.Stdout, doc.Agents[0])
		return exitOK
	}
	if len(refs) == 0 {
		printFleetStatus(os.Stdout, doc)
	} else {
		printAgentStatus(os.Stdout, doc.Agents)
	}
	return exitOK
}

func printFleetStatus(w io.Writer, doc statusDoc) {
	if len(doc.Agents) == 0 {
		fmt.Fprintln(w, "no agents")
	} else {
		printAgentStatus(w, doc.Agents)
	}
	if doc.KeepAwake == nil {
		fmt.Fprintln(w, awake.Status{Mode: awake.ModeOff}.Line())
	} else {
		fmt.Fprintln(w, doc.KeepAwake.Line)
	}
}

func printAgentStatus(w io.Writer, list []agentapi.Agent) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tSTATE\tHARNESS\tBRANCH\tWHY")
	for _, a := range list {
		h := a.Harness
		if h == "" {
			h = "-"
		}
		// BRANCH is only for an agent in a worktree hv made, where the branch
		// is what tells parallel agents' work apart.
		br := "-"
		if a.Worktree != nil && a.Worktree.Branch != "" {
			br = a.Worktree.Branch
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", a.Name, a.ID, a.State, h, br, ui.Truncate(a.Why, 70))
	}
	_ = tw.Flush()
}

func printAgent(w io.Writer, a agentapi.Agent) {
	tw := tabwriter.NewWriter(w, 0, 0, 1, ' ', 0)
	row := func(k, v string) {
		if v != "" {
			fmt.Fprintf(tw, "%s:\t%s\n", k, v)
		}
	}
	row("name", a.Name)
	row("id", a.ID)
	row("state", a.State)
	row("bucket", a.Bucket)
	row("why", a.Why)
	row("harness", a.Harness)
	row("cwd", a.CWD)
	if a.Worktree != nil {
		row("worktree", fmt.Sprintf("%s (branch %s)", a.Worktree.Name, a.Worktree.Branch))
	}
	row("command", strings.Join(a.Command, " "))
	if a.PID > 0 {
		row("pid", fmt.Sprint(a.PID))
	}
	if a.ExitCode != nil {
		row("exit code", fmt.Sprint(*a.ExitCode))
		row("exit reason", a.ExitReason)
	}
	if a.SinceSeconds != nil {
		row("since", fmt.Sprintf("%s (%s ago)", a.LastChange.Local().Format(time.RFC3339), time.Duration(*a.SinceSeconds)*time.Second))
	}
	if a.Queued > 0 {
		row("queued", fmt.Sprintf("%d message(s) held for delivery at rest (hv queue %s)", a.Queued, a.Name))
	}
	_ = tw.Flush()
}

// ---------------------------------------------------------------------------
// hv peek
// ---------------------------------------------------------------------------

// runPeek implements `hv peek <name|id> [-lines N] [-scrollback N] [-json] [-ansi]`
// and `hv peek <name|id> -grep <pattern> [-regex] [-scrollback N] [-json]`.
func runPeek(args []string) int {
	fs := newFlagSet("peek")
	lines := fs.Int("lines", 0, "print only the last N lines (0 = all)")
	scroll := fs.Int("scrollback", 0, "also include up to N lines of history above the screen")
	asJSON := fs.Bool("json", false, "print JSON (schema in docs/AGENT-API.md)")
	ansi := fs.Bool("ansi", false, "keep colours and attributes as ANSI escape sequences")
	grep := fs.String("grep", "", "print only the lines of the screen and its history that contain this `pattern` (smart case: any capital makes it exact)")
	regex := fs.Bool("regex", false, "-grep's pattern is a regular expression (Go RE2 syntax), not literal text")
	refs, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(refs) != 1 {
		fmt.Fprintln(os.Stderr, "hv: peek needs exactly one agent name or id")
		return exitUsage
	}
	if *lines < 0 || *scroll < 0 {
		fmt.Fprintln(os.Stderr, "hv: -lines and -scrollback cannot be negative")
		return exitUsage
	}
	if *regex && *grep == "" {
		fmt.Fprintln(os.Stderr, "hv: -regex needs -grep")
		return exitUsage
	}
	if *grep != "" {
		if *ansi {
			fmt.Fprintln(os.Stderr, "hv: -grep prints plain lines; it does not combine with -ansi")
			return exitUsage
		}
		if _, err := agentapi.GrepQuery(*grep, *regex); err != nil {
			fmt.Fprintf(os.Stderr, "hv: -grep: %v\n", err)
			return exitUsage
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	api, release, err := openAPI(ctx)
	defer release()
	if err != nil {
		return exitFor(noDaemon(err, "no agent "+refs[0]))
	}
	scr, err := api.Peek(ctx, refs[0], agentapi.PeekOptions{Scrollback: *scroll, Lines: *lines, ANSI: *ansi, Grep: *grep, Regex: *regex})
	if err != nil {
		return exitFor(err)
	}
	if *asJSON {
		if err := writeJSON(os.Stdout, scr); err != nil {
			return exitFor(err)
		}
		return exitOK
	}
	if scr.Grep != nil {
		for _, l := range grepLines(scr.Grep) {
			fmt.Println(l)
		}
		if scr.Grep.Capped {
			fmt.Fprintf(os.Stderr, "hv: stopped at %d matches\n", agentapi.GrepMax)
		}
		return exitOK
	}
	out := append(append([]string{}, scr.Scrollback...), scr.Lines...)
	if *ansi {
		out = scr.ANSI
	}
	for _, l := range out {
		fmt.Println(l)
	}
	return exitOK
}

// grepLines is the text form of a search: each matching line once, oldest
// first, as grep prints them.
func grepLines(g *agentapi.Grep) []string {
	out := make([]string, 0, len(g.Matches))
	last := 0
	for i, m := range g.Matches {
		if i > 0 && m.Line == last {
			continue
		}
		out = append(out, m.Text)
		last = m.Line
	}
	return out
}

// ---------------------------------------------------------------------------
// hv send
// ---------------------------------------------------------------------------

// runSend implements `hv send <name|id> [-no-submit] [-force] [-queue] [--] <text...>`,
// `hv send <name|id> -` to read the text from stdin, and
// `hv send -option <label> <name|id>` to answer a menu by naming an option.
func runSend(args []string) int {
	fs := newFlagSet("send")
	noSubmit := fs.Bool("no-submit", false, "paste the text but do not press the submit key")
	force := fs.Bool("force", false, "type even if the agent is not at rest (working, on a prompt, unidentified)")
	confirm := fs.Duration("confirm", 3*time.Second, "after submitting, wait up to this long to see the agent start working (0 = do not wait)")
	asJSON := fs.Bool("json", false, "print JSON (schema in docs/AGENT-API.md)")
	queue := fs.Bool("queue", false, "if the agent is not at rest, hold the text and let the daemon deliver it once, when it is")
	option := fs.String("option", "", "answer the menu on the agent's screen with the option of this exact `label` (for example a folder-trust dialog); no text is typed")
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if *option != "" {
		return runSendOption(pos, *option, *confirm, *asJSON)
	}
	if len(pos) < 2 {
		fmt.Fprintln(os.Stderr, "hv: send needs an agent and the text: hv send <name|id> [--] <text...>   (or - to read stdin)")
		return exitUsage
	}
	ref := pos[0]
	text := strings.Join(pos[1:], " ")
	if len(pos) == 2 && pos[1] == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20+1))
		if err != nil {
			return exitFor(fmt.Errorf("reading stdin: %w", err))
		}
		if len(b) > 1<<20 {
			fmt.Fprintln(os.Stderr, "hv: refusing more than 1 MiB of text")
			return exitUsage
		}
		text = string(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second+*confirm)
	defer cancel()
	api, release, err := openAPI(ctx)
	defer release()
	if err != nil {
		return exitFor(noDaemon(err, "no agent "+ref))
	}
	res, err := api.Send(ctx, ref, text, agentapi.SendOptions{NoSubmit: *noSubmit, Force: *force, Confirm: *confirm, Queue: *queue})
	if *asJSON && (err == nil || res.Agent.ID != "") {
		_ = writeJSON(os.Stdout, res)
	}
	if err != nil {
		return exitFor(err)
	}
	if !*asJSON && res.Queued {
		fmt.Printf("held %d bytes for %s as message %s (it is %s; %d held): the daemon types it once, when the agent is at rest with an empty box. Cancel: hv queue cancel %s %s\n",
			res.Bytes, res.Agent.Name, res.QueueID, res.Agent.State, res.Pending, res.Agent.Name, res.QueueID)
		return exitOK
	}
	if !*asJSON {
		what := "sent"
		if !res.Submitted {
			what = "pasted (not submitted)"
		}
		line := fmt.Sprintf("%s %d bytes to %s (was %s", what, res.Bytes, res.Agent.Name, res.Agent.State)
		if res.Answered {
			line = fmt.Sprintf("answered %s's menu by pressing %s (was %s", res.Agent.Name, strings.Join(res.Keys, " "), res.Agent.State)
		}
		if res.StateAfter != "" {
			line += ", now " + res.StateAfter
		}
		fmt.Println(line + ")")
	}
	return exitOK
}

// runSendOption is `hv send -option <label> <name|id>`: answer the menu on the
// screen by naming the option (issue #37).
func runSendOption(pos []string, label string, confirm time.Duration, asJSON bool) int {
	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "hv: send -option takes the agent and nothing else: hv send -option \"<label>\" <name|id>")
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second+confirm)
	defer cancel()
	api, release, err := openAPI(ctx)
	defer release()
	if err != nil {
		return exitFor(noDaemon(err, "no agent "+pos[0]))
	}
	res, err := api.Choose(ctx, pos[0], label, agentapi.SendOptions{Confirm: confirm})
	if asJSON && (err == nil || res.Agent.ID != "") {
		_ = writeJSON(os.Stdout, res)
	}
	if err != nil {
		return exitFor(err)
	}
	if !asJSON {
		line := fmt.Sprintf("answered %s's menu with %q by pressing %s (was %s", res.Agent.Name, label, strings.Join(res.Keys, " "), res.Agent.State)
		if res.StateAfter != "" {
			line += ", now " + res.StateAfter
		}
		fmt.Println(line + ")")
	}
	return exitOK
}

// ---------------------------------------------------------------------------
// hv queue
// ---------------------------------------------------------------------------

// runQueue implements `hv queue [-json] [name|id...]`, which lists the
// messages `hv send -queue` holds and what became of recent ones, and
// `hv queue cancel <name|id> <message-id|all>`.
func runQueue(args []string) int {
	if len(args) > 0 && args[0] == "cancel" {
		return runQueueCancel(args[1:])
	}
	fs := newFlagSet("queue")
	asJSON := fs.Bool("json", false, "print JSON (schema in docs/AGENT-API.md)")
	refs, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	api, release, err := openAPI(ctx)
	defer release()
	if err != nil {
		return exitFor(noDaemon(err, "nothing queued"))
	}
	doc, err := api.Queued(ctx, refs)
	if err != nil && (len(refs) > 0 || len(doc.Queues) == 0) {
		return exitFor(err)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "hv: %v\n", err)
	}
	if *asJSON {
		if err := writeJSON(os.Stdout, doc); err != nil {
			return exitFor(err)
		}
		return exitOK
	}
	printQueues(os.Stdout, doc)
	return exitOK
}

func printQueues(w io.Writer, doc agentapi.QueueDoc) {
	if len(doc.Queues) == 0 {
		fmt.Fprintln(w, "nothing queued")
		return
	}
	for _, q := range doc.Queues {
		name := "(gone session " + q.Key + ")"
		if q.Agent != nil {
			name = fmt.Sprintf("%s (%s, %s)", q.Agent.Name, q.Agent.ID, q.Agent.State)
		}
		fmt.Fprintln(w, name)
		if q.Claimed != nil {
			fmt.Fprintf(w, "  %s  being delivered  %s\n", q.Claimed.Item.ID, ui.Truncate(oneLine(q.Claimed.Item.Text), 60))
		}
		for _, it := range q.Pending {
			fmt.Fprintf(w, "  %s  held since %s  %s\n", it.ID, it.QueuedAt.Local().Format("15:04:05"), ui.Truncate(oneLine(it.Text), 60))
		}
		for i := len(q.History) - 1; i >= 0 && i >= len(q.History)-5; i-- {
			r := q.History[i]
			line := fmt.Sprintf("  %s  %s at %s  %s", r.Item.ID, r.Outcome, r.At.Local().Format("15:04:05"), ui.Truncate(oneLine(r.Item.Text), 40))
			if r.Outcome != respond.OutcomeDelivered && r.Detail != "" {
				line += " — " + ui.Truncate(r.Detail, 80)
			}
			fmt.Fprintln(w, line)
		}
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func runQueueCancel(args []string) int {
	fs := newFlagSet("queue cancel")
	pos, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "hv: queue cancel needs an agent and a message id (or all): hv queue cancel <name|id> <message-id|all>")
		return exitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	api, release, err := openAPI(ctx)
	defer release()
	if err != nil {
		return exitFor(noDaemon(err, "no agent "+pos[0]))
	}
	got, err := api.CancelQueued(ctx, pos[0], pos[1])
	if err != nil {
		return exitFor(err)
	}
	if len(got) == 0 {
		fmt.Println("nothing was held")
		return exitOK
	}
	for _, it := range got {
		fmt.Printf("cancelled %s  %s\n", it.ID, ui.Truncate(oneLine(it.Text), 60))
	}
	return exitOK
}

// ---------------------------------------------------------------------------
// hv wait
// ---------------------------------------------------------------------------

// runWait implements `hv wait [name|id...] [-for C] [-timeout D] [-json]`.
func runWait(args []string) int {
	fs := newFlagSet("wait")
	names := make([]string, 0, 5)
	for _, c := range agentapi.Conditions() {
		names = append(names, string(c))
	}
	forFlag := fs.String("for", string(agentapi.ForStopped), "condition: "+strings.Join(names, ", "))
	timeout := fs.Duration("timeout", 0, "give up after this long, exiting 5 (0 = wait for ever)")
	interval := fs.Duration("interval", 500*time.Millisecond, "how often to look")
	edge := fs.Bool("edge", false, "ignore agents already in the state when the wait starts; wait for the next time")
	settle := fs.Duration("settle", 0, "the state must hold this long before it counts")
	asJSON := fs.Bool("json", false, "print JSON (schema in docs/AGENT-API.md)")
	refs, code, done := parseOrExit(fs, args)
	if done {
		return code
	}
	cond, err := agentapi.ParseCondition(*forFlag)
	if err != nil {
		return exitFor(err)
	}
	if *interval < 50*time.Millisecond {
		*interval = 50 * time.Millisecond
	}

	ctx, cancel := signalContext()
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
	api, release, err := openAPI(dctx)
	dcancel()
	defer release()
	if err != nil {
		return exitFor(noDaemon(err, "nothing to wait for"))
	}
	res, err := api.Wait(ctx, agentapi.WaitOptions{
		Refs: refs, For: cond, Timeout: *timeout, Interval: *interval, Edge: *edge, Settle: *settle,
	})
	if *asJSON && (err == nil || res.TimedOut) {
		_ = writeJSON(os.Stdout, res)
	}
	if err != nil {
		return exitFor(err)
	}
	if !*asJSON && res.Agent != nil {
		// NAME STATE WHY, as documented; an exited agent's why leads with
		// "finished: exit 0" or "failed: ...", so a script can cut field 3.
		fmt.Printf("%s\t%s\t%s\n", res.Agent.Name, res.Agent.State, res.Agent.Why)
	}
	return exitOK
}
