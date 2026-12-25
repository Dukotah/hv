package roster

import (
	"context"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/hook"
)

// Which conversation each agent is in, and waiting for its old process.
//
// Continuing "the most recent conversation in this folder" brings back the
// wrong one when two agents share a folder, and Claude Code shows a restored
// agent as a copy when the conversation it reopens is still held by a process
// that has not finished exiting (#31). So the roster records, per agent, the
// conversation id where hv can learn it, and the process it was recorded
// from, and restore resumes by id after that process is gone.
//
// Where the id comes from. The pane's command line does not have it (`claude`
// alone picks a new one), and `claude agents --json` lists interactive
// sessions by the pid of whoever started them but costs a CLI run per poll.
// Two sources are read instead. Claude Code's own pid files come first (see
// sessionfile.go): they need no setup. The hook state files fill in the
// panes those leave unknown: every hook
// report names its session_id and the agent process it ran under (the
// ancestor walk in internal/hook), so the newest report whose process is the
// pane's process (or a child of it, for a launcher such as a .cmd shim) names
// the conversation the pane is in now, /clear and /resume included. With
// neither, or where no pid can be checked (macOS), the id stays unknown, and
// restore continues the folder's latest conversation for at most one pane in
// each folder (see RestoreBatch).

// sessionIDs maps pane process ids to the conversation each is in. want is
// the pane pids to look up, each with the harness id its agent reports hooks
// as. A variable so tests can stand in for the hook state directory.
var sessionIDs = hookSessionIDs

// processStart is hook.ProcessStart, a variable for tests.
var processStart = hook.ProcessStart

// launcherDepth is how far up from a hook's agent process a pane's process
// may be: claude.cmd → cmd.exe → node.exe on Windows is one level.
const launcherDepth = 3

// annotate fills in each pane's process start time and, for agents that can
// resume a conversation by id, the conversation id.
func annotate(out []Entry) []Entry {
	var panes []*Pane
	for i := range out {
		for j := range out[i].Panes {
			panes = append(panes, &out[i].Panes[j])
		}
	}
	want := map[int]string{}
	for _, p := range panes {
		if p.PID <= 0 {
			continue
		}
		if t, ok := processStart(p.PID); ok {
			p.Started = t
		}
		if a, ok := agents.ForCommand(p.Command); ok && len(a.ResumeID) > 0 {
			want[p.PID] = a.Harness
		}
	}
	if len(want) == 0 {
		return out
	}
	ids := claudePidSessionIDs(want)
	rest := map[int]string{}
	for pid, h := range want {
		if ids[pid] == "" {
			rest[pid] = h
		}
	}
	if len(rest) > 0 {
		for pid, id := range sessionIDs(rest) {
			ids[pid] = id
		}
	}
	for _, p := range panes {
		if _, ok := want[p.PID]; ok {
			p.SessionID = ids[p.PID]
		}
	}
	return out
}

// hookSessionIDs reads the hook state directory. For each pane the newest
// report from its live process decides; a newest report that says the session
// ended leaves the id unknown rather than falling back to an older one.
func hookSessionIDs(want map[int]string) map[int]string {
	list, _ := (&hook.Store{}).Load() // newest first; a bad file costs only itself
	out := map[int]string{}
	decided := map[int]bool{}
	for _, e := range list {
		if len(decided) == len(want) {
			break
		}
		if e.PID <= 0 || e.SessionID == "" || !e.ProcessLive() {
			continue
		}
		pane, ok := paneOf(e.PID, want)
		if !ok || decided[pane] {
			continue
		}
		harness := e.Harness
		if harness == "" {
			harness = hook.HarnessClaudeCode
		}
		if harness != want[pane] {
			continue
		}
		decided[pane] = true
		if !e.Ended {
			out[pane] = e.SessionID
		}
	}
	return out
}

// paneOf finds which wanted pane pid is pid itself or one of its nearest
// ancestors.
func paneOf(pid int, want map[int]string) (int, bool) {
	for i := 0; i <= launcherDepth && pid > 1; i++ {
		if _, ok := want[pid]; ok {
			return pid, true
		}
		ppid, ok := hook.ParentPID(pid)
		if !ok {
			return 0, false
		}
		pid = ppid
	}
	return 0, false
}

// ExitWait is how long Bring waits for an entry's old process to exit before
// starting its successor anyway. A daemon that stopped its agents has them
// gone in well under it.
var ExitWait = 10 * time.Second

// waitGone returns once the process e was recorded from is gone, or ExitWait
// has passed, or ctx ends. An entry with no process start time (an old roster
// file, or a platform where hv cannot read one) is not waited for: a bare pid
// may long since name some other process.
func waitGone(ctx context.Context, e Entry) {
	if e.PID <= 0 || e.Started == 0 {
		return
	}
	deadline := time.Now().Add(ExitWait)
	for {
		t, ok := processStart(e.PID)
		if !ok || t != e.Started || !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}
