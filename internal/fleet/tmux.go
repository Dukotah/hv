package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// tmuxFormat asks tmux for one line per pane: the pane's own process and the
// target string an action would use to jump there.
const tmuxFormat = "#{pane_pid} #{session_name}:#{window_index}.#{pane_index}"

// maxTreeDepth bounds the descendant walk. A pane holds a shell, maybe a
// multiplexer wrapper, then the agent, then its children; anything deeper is a
// build tree we do not need to enumerate and must not spend the UI's frame on.
const maxTreeDepth = 8

// Tmux maps a PID to the tmux pane it runs in, which is what makes an
// interactive session — one hv does not own and cannot attach to — jumpable.
//
// tmux may not be running, or not installed. Neither is an error: there are
// simply no mappings, every TmuxTarget stays empty, and the Console still shows
// the fleet. Treating "no server" as a failure would put a red error in front of
// every user who does not use tmux.
type Tmux struct {
	// Bin is the tmux executable; "" means "tmux" on PATH.
	Bin string
	// Run replaces the exec call, for tests. It must honour the context.
	Run func(ctx context.Context) ([]byte, error)
	// Descendants lists a pid's process-tree descendants. nil reads the
	// process table itself (procfs.go), building the parent map ONCE for the
	// whole pane list — see Targets. A caller that sets this field pays
	// whatever its own implementation costs per pane.
	Descendants func(ctx context.Context, pid int) ([]int, error)
}

// Targets returns pid -> "session:window.pane" for every pane process and every
// descendant of one. An empty map with a nil error means no tmux server.
//
// The process table is read once for the whole pane list, not once per pane:
// the parent map is identical for every pane, and Targets runs on a UI refresh,
// where N full /proc walks for N panes is the difference between a scan and a
// stall.
func (t *Tmux) Targets(ctx context.Context) (map[int]string, error) {
	out, err := t.run(ctx)
	if err != nil {
		if isNoTmuxServer(err, out) {
			return map[int]string{}, nil
		}
		return map[int]string{}, err
	}

	panes, perr := parseTmuxPanes(out)
	if len(panes) == 0 {
		// Nothing to map. A marker line on stdout here means no server or no
		// sessions, which is silence rather than failure. The marker is only
		// consulted when no pane parsed, so a real pane list can never be
		// thrown away because a session happens to be named after one.
		if isNoTmuxServer(nil, out) {
			return map[int]string{}, nil
		}
		return map[int]string{}, perr
	}

	targets := make(map[int]string, len(panes)*4)
	var errs []error
	errs = append(errs, perr)
	walk := t.Descendants
	if walk == nil {
		kids, kerr := childMapFn(ctx)
		if kerr != nil {
			// Pane processes themselves are still mappable: the agent is
			// usually a descendant, but half an answer beats none.
			errs = append(errs, fmt.Errorf("tmux: reading the process tree: %w", kerr))
		}
		walk = func(context.Context, int) ([]int, error) { return nil, nil }
		if kids != nil {
			walk = func(_ context.Context, pid int) ([]int, error) { return walkTree(kids, pid), nil }
		}
	}
	for _, p := range panes {
		if ctx.Err() != nil {
			return targets, errors.Join(append(errs, ctx.Err())...)
		}
		if _, seen := targets[p.pid]; !seen {
			targets[p.pid] = p.target
		}
		kids, kerr := walk(ctx, p.pid)
		if kerr != nil {
			errs = append(errs, fmt.Errorf("tmux pane %s (pid %d): %w", p.target, p.pid, kerr))
		}
		for _, kid := range kids {
			if _, seen := targets[kid]; !seen {
				targets[kid] = p.target
			}
		}
	}
	return targets, errors.Join(errs...)
}

// Annotate fills TmuxTarget on every session whose PID sits inside a pane. It
// returns the sessions either way: a tmux failure may not cost us the fleet.
func (t *Tmux) Annotate(ctx context.Context, sessions []Session) ([]Session, error) {
	targets, err := t.Targets(ctx)
	if len(targets) == 0 {
		return sessions, err
	}
	for i := range sessions {
		if sessions[i].PID <= 0 {
			continue
		}
		if target, ok := targets[sessions[i].PID]; ok {
			sessions[i].TmuxTarget = target
		}
	}
	return sessions, err
}

func (t *Tmux) run(ctx context.Context) ([]byte, error) {
	if t.Run != nil {
		return t.Run(ctx)
	}
	bin := t.Bin
	if bin == "" {
		bin = "tmux"
	}
	if _, err := exec.LookPath(bin); err != nil {
		// tmux is not installed. Not an error: no panes exist to map.
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, bin, "list-panes", "-a", "-F", tmuxFormat)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if isNoTmuxServer(nil, stderr.Bytes()) {
			return nil, nil
		}
		if stderr.Len() > 0 {
			return stdout.Bytes(), fmt.Errorf("%s list-panes: %w: %s", bin, err, trimStderr(stderr.Bytes()))
		}
		return stdout.Bytes(), fmt.Errorf("%s list-panes: %w", bin, err)
	}
	return stdout.Bytes(), nil
}

// noServerMarkers are what tmux says when there is nothing to talk to. They are
// matched as text because tmux reports all of them as a plain exit 1.
var noServerMarkers = []string{
	"no server running",
	"error connecting to",
	"no current client",
	"failed to connect to server",
	"no sessions",
}

func isNoTmuxServer(err error, out []byte) bool {
	hay := strings.ToLower(string(out))
	if err != nil {
		hay += " " + strings.ToLower(err.Error())
		if errors.Is(err, exec.ErrNotFound) {
			return true
		}
	}
	for _, m := range noServerMarkers {
		if strings.Contains(hay, m) {
			return true
		}
	}
	return false
}

type tmuxPane struct {
	pid    int
	target string
}

// parseTmuxPanes reads the tmuxFormat lines. A malformed line is reported and
// the rest are kept.
func parseTmuxPanes(out []byte) ([]tmuxPane, error) {
	var panes []tmuxPane
	var errs []error
	for _, raw := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		pidStr, target, ok := strings.Cut(line, " ")
		if !ok || target == "" {
			errs = append(errs, fmt.Errorf("tmux list-panes: cannot parse %q", line))
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
		if err != nil || pid <= 0 {
			errs = append(errs, fmt.Errorf("tmux list-panes: bad pane_pid in %q", line))
			continue
		}
		panes = append(panes, tmuxPane{pid: pid, target: strings.TrimSpace(target)})
	}
	return panes, errors.Join(errs...)
}
