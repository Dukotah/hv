package fleet

import (
	"context"
	"sort"
	"strings"

	"github.com/Dukotah/hv/internal/hv/agents"
	"github.com/Dukotah/hv/internal/hv/winproc"
)

// platformProcs is the Windows process table, shaped like the /proc one.
//
// Two fields are honestly absent. Argv and CWD live in the target process's own
// memory (its PEB) and reading them means ReadProcessMemory on another process,
// which is exactly the behaviour endpoint security products flag; hv is a tool
// people run next to their source code, so it does not do that. Identification
// works from the image name and path, and the Claude Code listing already
// supplies the working directory for the sessions it knows.
//
// The one place arguments are consulted is to drop Claude's own service
// processes, and that asks the kernel for the command line (winproc.Args)
// rather than reading the process.
func platformProcs(ctx context.Context) ([]Proc, error) {
	snap, err := winproc.Snapshot()
	if err != nil {
		return nil, err
	}
	out := make([]Proc, 0, 16)
	for _, e := range snap {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// A handle per process on the whole machine is a few hundred syscalls
		// every poll for names that can never be an agent. Only candidates pay.
		if !agentImageNames[e.Name] {
			continue
		}
		if e.Name == "claude" {
			if args, ok := winproc.Args(e.PID); ok && isClaudeService(args) {
				continue
			}
		}
		p := Proc{PID: e.PID, PPID: e.PPID, Comm: e.Name}
		if d, ok := winproc.Query(e.PID); ok {
			if isDesktopApp(d.Image) {
				continue
			}
			p.Started = d.Started
			p.Exe = d.Image
			if d.Image != "" {
				p.Argv = []string{d.Image}
			}
		}
		// An interpreter's image says nothing about which agent it runs:
		// Gemini CLI, Qwen Code, Copilot and Amp are all node.exe. Their
		// manifests identify them by the script on the command line, so for
		// these few images, and only these, the kernel is asked for it (the
		// same query isClaudeService makes; no memory of the process is read).
		if interpreterImages[e.Name] {
			if args, ok := winproc.Args(e.PID); ok && len(args) > 0 {
				p.Argv = args
			}
		}
		out = append(out, p)
	}
	out = dropClaudePlumbing(out)
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

// dropClaudePlumbing removes Claude Code's own helper processes.
//
// One background agent is four claude.exe processes: the daemon, a pty host, the
// session, and whatever the session spawns. Only Claude's own listing can say
// which is which (it is in the arguments, which hv does not read here), and that
// listing already reports those sessions properly. So a claude process that is
// the parent or the child of another claude process is plumbing, and showing it
// gave the Inbox a row of "pid:14724 · state unknown" per helper. A claude
// started by a shell or by hv has neither relation and is kept.
func dropClaudePlumbing(in []Proc) []Proc {
	claude := map[int]bool{}
	for _, p := range in {
		if p.Comm == "claude" {
			claude[p.PID] = true
		}
	}
	parent := map[int]bool{}
	for _, p := range in {
		if p.Comm == "claude" && claude[p.PPID] {
			parent[p.PPID] = true
		}
	}
	out := in[:0]
	for _, p := range in {
		if p.Comm == "claude" && (claude[p.PPID] || parent[p.PID]) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// isClaudeService reports whether a claude command line is one of its own
// background services rather than an agent somebody is talking to.
//
// `claude daemon run` is the supervisor Claude Code leaves behind for its
// background sessions. It outlives the session that started it, so it has no
// claude parent and dropClaudePlumbing cannot tell it from an agent: it sat in
// the Inbox as "pid:22924 · state unknown" for as long as the machine was up.
//
// `claude agents` is hv's own question to Claude Code, asked on every poll. It
// lives for a moment, and for that moment the process scan listed the question
// as one more agent in an unknown state.
func isClaudeService(args []string) bool {
	if len(args) < 2 {
		return false
	}
	switch args[1] {
	case "daemon", "agents", "update", "doctor", "mcp":
		return true
	}
	return false
}

// agentImageNames are the image names worth opening a handle for. It is a
// pre-filter, not the identification: the harness registry still decides, from
// the name and the resolved path, whether a candidate is an agent and which.
var agentImageNames = func() map[string]bool {
	m := map[string]bool{
		"claude": true, "codex": true, "node": true, "bun": true, "deno": true,
		"gemini": true, "aider": true, "opencode": true, "goose": true, "amp": true,
		"cursor-agent": true, "python": true, "python3": true,
	}
	// Every agent hv can start must also be one it can see.
	for _, exe := range agents.Executables() {
		m[exe] = true
	}
	return m
}()

// interpreterImages run an agent's script rather than being one, so their
// command line is what identifies the agent.
var interpreterImages = map[string]bool{"node": true, "bun": true, "deno": true, "python": true, "python3": true}

// isDesktopApp reports whether an image is a desktop chat application rather
// than a terminal agent.
//
// The Claude desktop app's executable is also called claude.exe, and it is an
// Electron app: one window is seven processes (main, renderers, gpu, network,
// crashpad). Without this every one of them showed up in the Inbox as an agent
// in an unknown state. A Store-packaged app lives under WindowsApps and the
// classic installer under AnthropicClaude; the CLI lives in neither.
func isDesktopApp(image string) bool {
	p := strings.ToLower(strings.ReplaceAll(image, "/", `\`))
	return strings.Contains(p, `\windowsapps\`) || strings.Contains(p, `\anthropicclaude\`)
}

// platformChildMap is the parent→children map for the whole machine.
func platformChildMap(ctx context.Context) (map[int][]int, error) {
	snap, err := winproc.Snapshot()
	if err != nil {
		return nil, err
	}
	kids := make(map[int][]int, len(snap))
	for _, e := range snap {
		if e.PPID > 0 && e.PID != e.PPID {
			kids[e.PPID] = append(kids[e.PPID], e.PID)
		}
	}
	return kids, ctx.Err()
}
