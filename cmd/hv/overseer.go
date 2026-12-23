package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/overseer"
)

// overseerMode is the mode in force now. It is read from the config file each
// time, so a change applies to the next thing the overseer tries. A file that
// cannot be read, or names no mode, means watch: the careful end.
func overseerMode() overseer.Mode {
	cfg, err := config.LoadFile()
	if err != nil {
		return overseer.Watch
	}
	m, _ := overseer.Parse(cfg.OverseerMode)
	return m
}

func setOverseerMode(name string) (overseer.Mode, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("no mode given")
	}
	m, err := overseer.Parse(name)
	if err != nil {
		return "", err
	}
	cfg, err := config.LoadFile()
	if err != nil {
		return "", err
	}
	cfg.OverseerMode = string(m)
	return m, config.Save(cfg)
}

// runOverseer implements `hv overseer [-mode m] [-model m] [-d]` and
// `hv overseer mode [m]`.
func runOverseer(args []string) int {
	if len(args) > 0 && args[0] == "mode" {
		return runOverseerMode(args[1:], os.Stdout)
	}
	fs := newFlagSet("overseer")
	mode := fs.String("mode", "", "how much it may do unasked: watch, cautious, semi or auto (kept for next time)")
	model := fs.String("model", "", "the Claude model it runs on (default: Claude Code's own)")
	detached := fs.Bool("d", false, "start it but do not open it")
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "hv: overseer does not take %q (did you mean `hv overseer mode %s`?)\n", fs.Arg(0), fs.Arg(0))
		return exitUsage
	}
	if *mode != "" {
		if _, err := setOverseerMode(*mode); err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return exitUsage
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := ensureDaemon(ctx)
	if err != nil {
		return exitFor(err)
	}
	info, err := findOrStartOverseer(ctx, c, *model)
	_ = c.Close()
	if err != nil {
		return exitFor(err)
	}
	if *detached {
		m := overseerMode()
		fmt.Printf("%s\t%s\tmode %s: %s\n", info.ID, info.Name, m, m.Describe())
		return exitOK
	}
	return runAttach([]string{info.ID})
}

func findOrStartOverseer(ctx context.Context, c *daemon.Client, model string) (daemon.SessionInfo, error) {
	list, err := c.ListSessions(ctx)
	if err != nil {
		return daemon.SessionInfo{}, err
	}
	for _, s := range list {
		if isOverseer(s) {
			return s, nil // one is enough: two would answer each other's agents
		}
	}
	dir, err := overseerDir()
	if err != nil {
		return daemon.SessionInfo{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return daemon.SessionInfo{}, err
	}
	env := map[string]string{}
	if v := os.Getenv(daemon.InstanceEnv); v != "" {
		env[daemon.InstanceEnv] = v
	}
	cmd, err := overseer.Command(dir, exe, model, env)
	if err != nil {
		return daemon.SessionInfo{}, err
	}
	w, h := terminalSize(0, 0)
	return c.CreateSession(ctx, daemon.SessionCreateRequest{Name: "overseer", CWD: dir, Command: cmd, Cols: w, Rows: h})
}

// overseerDir is a folder of the overseer's own, so continuing its
// conversation can never pick up some project's.
func overseerDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	name := "overseer"
	if v := strings.TrimSpace(os.Getenv(daemon.InstanceEnv)); v != "" {
		name += "-" + filepath.Base(v)
	}
	dir := filepath.Join(base, "hv", name)
	return dir, os.MkdirAll(dir, 0o700)
}

// isOverseer reports whether s is a running overseer.
func isOverseer(s daemon.SessionInfo) bool {
	return len(s.Panes) > 0 && !s.Panes[0].Exited && overseer.Is(s.Panes[0].Command)
}

func runOverseerMode(args []string, w io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintln(os.Stderr, "hv: overseer mode takes one mode")
		return exitUsage
	}
	if len(args) == 1 {
		m, err := setOverseerMode(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return exitUsage
		}
		fmt.Fprintf(w, "overseer mode is now %s: %s\n", m, m.Describe())
		return exitOK
	}
	now := overseerMode()
	for _, m := range overseer.Modes {
		mark := " "
		if m == now {
			mark = "*"
		}
		fmt.Fprintf(w, "%s %-9s %s\n", mark, m, m.Describe())
	}
	return exitOK
}

// runOverseerGate is the overseer's PreToolUse hook: Claude Code gives it the
// call on stdin and does what it answers. If it fails to answer, Claude Code
// falls back to asking the person, because the overseer runs with permission
// prompts on.
func runOverseerGate(in io.Reader, out io.Writer, mode overseer.Mode) int {
	var call struct {
		Tool  string          `json:"tool_name"`
		Input json.RawMessage `json:"tool_input"`
	}
	_ = json.NewDecoder(io.LimitReader(in, 4<<20)).Decode(&call)
	tool, ours := strings.CutPrefix(call.Tool, overseer.ToolPrefix)
	if !ours {
		tool = "" // some other server's list_agents is not ours
	}
	d, why := overseer.Decide(mode, tool, call.Input)
	_ = json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": d, "permissionDecisionReason": "hv: " + why,
	}})
	return 0
}

// overseerGuard is the same rule inside the MCP server, for `hv mcp -overseer`.
// It cannot tell whether a person was asked, so it refuses only what the mode
// never allows, and the overseer acting on itself.
func overseerGuard(ctx context.Context, tool string, args json.RawMessage) error {
	if d, why := overseer.Decide(overseerMode(), tool, args); d == overseer.Deny {
		return fmt.Errorf("refused: %s", why)
	}
	if tool != "send_to_agent" && tool != "stop_agent" {
		return nil
	}
	var a struct {
		Agent string `json:"agent"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil // the tool itself reports bad arguments, and does nothing
	}
	c, err := dialDaemon(ctx)
	if err != nil {
		return nil // no daemon: the tool says so
	}
	defer func() { _ = c.Close() }()
	list, err := c.ListSessions(ctx)
	if err != nil {
		return err
	}
	if s, err := agentapi.Resolve(list, a.Agent); err == nil && isOverseer(s) {
		return errors.New("refused: that is you, the overseer")
	}
	return nil
}

// nudger tells the overseer when another agent finishes or starts waiting, so
// that it need not sit in a wait call, where the person could not talk to it.
// It runs in the daemon's watcher.
type nudger struct {
	mem     notify.Memory
	pid     int // the overseer last seen; a new one is greeted
	mode    overseer.Mode
	pending []string
}

// maxPending bounds what a long-busy overseer is told at once.
const maxPending = 20

type sendFunc func(ctx context.Context, ref, text string) error

func (n *nudger) step(ctx context.Context, agents []agentapi.Agent, started time.Time, mode overseer.Mode, send sendFunc) {
	var ov *agentapi.Agent
	others := make([]agentapi.Agent, 0, len(agents))
	for i := range agents {
		if overseer.Is(agents[i].Command) {
			if !agents[i].Exited {
				ov = &agents[i]
			}
			continue
		}
		others = append(others, agents[i])
	}
	if ov == nil {
		*n = nudger{}
		return
	}
	var ns []notify.Notification
	n.mem, ns = notify.Decide(n.mem, agentObservations(others), time.Now(), notify.Policy{
		Finished: true, PollStartedAt: started,
		// No rate limit: Decide drops what it holds back, and an agent's
		// second question matters as much as its first.
		Window: time.Nanosecond,
	})
	if ov.PID != n.pid {
		// The greeting asks for a look at everything, which covers ns.
		n.pid, n.mode, n.pending, ns = ov.PID, mode, []string{fmt.Sprintf("you have just started, in %s mode (it %s). Look over every chat and say what needs me.", mode, mode.Describe())}, nil
	}
	if mode != n.mode {
		n.mode = mode
		n.pending = append(n.pending, fmt.Sprintf("your mode is now %s (it %s)", mode, mode.Describe()))
	}
	for _, x := range ns {
		n.pending = append(n.pending, plain(x.Title()))
	}
	if len(n.pending) > maxPending {
		n.pending = n.pending[len(n.pending)-maxPending:]
	}
	if len(n.pending) == 0 || ov.Bucket != agentapi.BucketFinished {
		return
	}
	// Refused means nothing was typed (it is busy, or the person has a draft
	// in the box): keep it for the next poll. Any other failure may have typed
	// it, and hv never delivers twice.
	if err := send(ctx, ov.ID, "[hv] "+strings.Join(n.pending, "; ")); !errors.Is(err, agentapi.ErrRefused) {
		n.pending = nil
	}
}

// plain makes an agent's name safe to type.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
