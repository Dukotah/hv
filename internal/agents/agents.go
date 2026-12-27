// Package agents is hv's table of the coding-agent CLIs it knows how to start.
//
// hv runs any command in a pane, so an agent missing from this table still
// works as a plain pane. What the table adds is the part a generic multiplexer
// cannot guess:
//
//   - which harness manifest (tuios.dev/harness) identifies the agent and reads
//     its screen, so the Console can say working / idle / needs input;
//   - the flag that turns the agent's permission prompts off, so the
//     skip_permissions setting means the right thing for every agent and never
//     hands Claude's flag to some other CLI;
//   - the arguments that reopen the agent's most recent conversation in a
//     folder, so `hv restore` brings an agent back where it was;
//   - the keys the agent's TUI handles itself, so hv checks keymap conflicts
//     against the detected agent rather than assuming every pane is Claude Code.
//
// A field is filled only where the flag is known from the agent's own help or
// documentation (the Source field of each entry says where). Empty means "hv
// does not know", and hv then does the plain, safe thing: no flag, a fresh
// start. A guessed flag would make the agent refuse to start, which is worse
// than not skipping a prompt.
//
// Adding an agent is one entry in builtins (see docs/AGENTS-SUPPORTED.md).
package agents

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"tuios.dev/harness"

	"github.com/Dukotah/hv/internal/input"
)

// Agent is one coding-agent CLI.
type Agent struct {
	// Name is the short name: the config key (`"agent": "codex"`), the value
	// of `hv new -agent`, and the label the Console shows on a row.
	Name string
	// Display is the human name.
	Display string
	// Harness is the tuios.dev/harness manifest id that identifies the agent's
	// process and classifies its screen. It must name a bundled manifest.
	Harness string
	// Exe are the executable base names the agent is installed as, without an
	// extension. The first is what a new pane runs.
	Exe []string
	// Command is the command a new pane runs when it differs from Exe[0]
	// alone (goose needs its `session` subcommand).
	Command []string

	// SkipPermissions are the arguments that start the agent without
	// permission prompts. Empty: hv knows no such flag, and skip_permissions
	// adds nothing to this agent.
	SkipPermissions []string
	// SkipEquivalents are other spellings that already mean the same thing;
	// a command holding one is not given SkipPermissions a second time.
	SkipEquivalents []string

	// Continue are the arguments that reopen the most recent conversation in
	// the working directory. Empty: restore relaunches the agent fresh.
	Continue []string
	// ContinueSub says Continue is a subcommand (`codex resume --last`): it
	// goes straight after the program, and of the original arguments only
	// the flags the subcommand is known to take are carried over.
	ContinueSub bool
	// ContinueAfter, when set, is the subcommand the original command must
	// start with for Continue to be appended (`goose session` → `goose
	// session --resume`). A command without it is relaunched as it was.
	ContinueAfter string
	// Resumes are arguments that show a command already reopens a
	// conversation; restore leaves such a command alone. A trailing "=" means
	// a prefix ("--resume=").
	Resumes []string
	// History reports whether the agent has a saved conversation for dir.
	// known=false means hv cannot tell; restore then tries Continue and falls
	// back to a fresh start if the agent exits at once.
	History func(dir string) (has, known bool)

	// ResumeID are the arguments that reopen ONE conversation by its id; the
	// id goes straight after them (`claude --resume <id>`). Restore uses them
	// when it knows which conversation the agent was in, so two agents in one
	// folder come back as their own conversations rather than both as the
	// folder's latest. Empty: hv never resumes this agent by id.
	ResumeID []string
	// ResumeValue are the entries of Resumes that take a value (`--resume
	// <id>`), so the old value goes with the flag when a resume is replaced.
	ResumeValue []string
	// SessionHistory reports whether the conversation id is saved for dir.
	// known=false means hv cannot tell.
	SessionHistory func(dir, id string) (has, known bool)

	// ReservedKeys are the chords this agent's TUI handles itself, so hv can
	// warn when its own keymap would shadow one. Empty: hv has no verified
	// reserved-key list for this agent and reports no conflicts rather than
	// applying another agent's list.
	ReservedKeys []input.ReservedKey

	// Source says where the flags above come from, for the support matrix.
	Source string
}

// LaunchCommand is what a new pane runs for this agent.
func (a Agent) LaunchCommand() []string {
	if len(a.Command) > 0 {
		return slices.Clone(a.Command)
	}
	if len(a.Exe) > 0 {
		return []string{a.Exe[0]}
	}
	return []string{a.Name}
}

var builtins = []Agent{
	{
		Name: "claude", Display: "Claude Code", Harness: "claude-code",
		Exe:             []string{"claude"},
		SkipPermissions: []string{"--dangerously-skip-permissions"},
		SkipEquivalents: []string{"--permission-mode=bypassPermissions"},
		Continue:        []string{"--continue"},
		Resumes:         []string{"--continue", "-c", "--resume", "-r", "--resume="},
		History:         claudeHistory,
		ResumeID:        []string{"--resume"},
		ResumeValue:     []string{"--resume", "-r"},
		SessionHistory:  claudeSessionHistory,
		ReservedKeys:    input.ClaudeCodeReserved(),
		Source:          "claude --help (-r/--resume [value]: resume a conversation by session ID); harness manifest claude-code ([resume] continue, keep_risky). Measured on this machine.",
	},
	{
		Name: "codex", Display: "Codex CLI", Harness: "codex",
		Exe:             []string{"codex"},
		SkipPermissions: []string{"--dangerously-bypass-approvals-and-sandbox"},
		SkipEquivalents: []string{"--yolo"},
		Continue:        []string{"resume", "--last"},
		ContinueSub:     true,
		Resumes:         []string{"resume"},
		History:         codexHistory,
		Source:          "verified against codex-cli 0.175.0 --help and `codex resume --help` (--dangerously-bypass-approvals-and-sandbox, which resume also takes; resume --last); started and restored under hv. --yolo is the manifest's alias and is not in --help. Behaviour past login not exercised.",
	},
	{
		Name: "gemini", Display: "Gemini CLI", Harness: "gemini-cli",
		Exe:             []string{"gemini"},
		SkipPermissions: []string{"--approval-mode=yolo"},
		SkipEquivalents: []string{"--yolo", "-y"},
		Continue:        []string{"--resume", "latest"},
		Resumes:         []string{"--resume", "-r", "--resume="},
		ReservedKeys:    input.GeminiCLIReserved(),
		Source:          "verified against gemini 0.72.1 --help (--approval-mode yolo, -y/--yolo, -r/--resume latest); started and restored under hv with both. Behaviour past sign-in not exercised.",
	},
	{
		Name: "opencode", Display: "OpenCode", Harness: "opencode",
		Exe:             []string{"opencode"},
		SkipPermissions: []string{"--auto"},
		Continue:        []string{"--continue"},
		Resumes:         []string{"--continue", "-c", "--session", "-s", "--session="},
		Source:          "verified against opencode 1.19.6 --help (--auto auto-approves permissions not explicitly denied; -c/--continue; -s/--session); started and restored under hv, and it reaches its idle prompt with no account (a free model is offered).",
	},
	{
		Name: "aider", Display: "Aider", Harness: "aider",
		Exe:             []string{"aider"},
		SkipPermissions: []string{"--yes-always"},
		Continue:        []string{"--restore-chat-history"},
		Resumes:         []string{"--restore-chat-history"},
		History:         aiderHistory,
		Source:          "verified against aider 0.86.2 --help (--yes-always, --restore-chat-history); started and restored under hv. Aider writes .aider.chat.history.md as soon as it starts. Behaviour past an LLM key not exercised.",
	},
	{
		Name: "cursor", Display: "Cursor CLI", Harness: "cursor-agent",
		Exe:             []string{"cursor-agent"},
		SkipPermissions: []string{"--force"},
		SkipEquivalents: []string{"-f", "--yolo"},
		Continue:        []string{"resume"},
		ContinueSub:     true,
		Resumes:         []string{"resume", "--resume", "--resume=", "--continue"},
		Source:          "verified against cursor-agent 2026.12.04-3564be9 --help (-f/--force, --yolo alias, `resume` subcommand for the latest chat, --resume [id], --continue); started under hv. The installer also links the generic name `agent`, which hv does not claim. Behaviour past login not exercised.",
	},
	{
		Name: "copilot", Display: "GitHub Copilot CLI", Harness: "copilot",
		Exe:             []string{"copilot"},
		SkipPermissions: []string{"--allow-all"},
		SkipEquivalents: []string{"--yolo", "--allow-all-tools"},
		Continue:        []string{"--continue"},
		Resumes:         []string{"--continue", "--resume", "--resume="},
		Source:          "verified against copilot 1.0.123 --help (--allow-all, --yolo, --allow-all-tools, --continue, -r/--resume[=id]); started and restored under hv. Behaviour past the folder-trust dialog and login not exercised.",
	},
	{
		Name: "amp", Display: "Amp", Harness: "amp",
		Exe:             []string{"amp"},
		SkipPermissions: []string{"--dangerously-allow-all"},
		Continue:        []string{"threads", "continue", "--last"},
		ContinueSub:     true,
		Resumes:         []string{"threads", "thread", "t", "last", "l"},
		Source:          "verified against amp 0.0.1796760038 --help: `threads continue --last` continues the last thread in this checkout (`amp last` is the same); --dangerously-allow-all is hidden from --help but accepted (unknown options are refused). Signed out, the continue exits 1 and hv falls back to a fresh start.",
	},
	{
		Name: "goose", Display: "goose", Harness: "goose",
		Exe:           []string{"goose"},
		Command:       []string{"goose", "session"},
		Continue:      []string{"--resume"},
		ContinueAfter: "session",
		Resumes:       []string{"--resume", "-r"},
		Source:        "verified against goose 1.62.0 `goose session --help` (-r/--resume continues the most recently used session) and `goose --help` (no flag turns approvals off: GOOSE_MODE in its config does); started and restored under hv. Behaviour past provider setup not exercised.",
	},
	{
		Name: "qwen", Display: "Qwen Code", Harness: "qwen",
		Exe:             []string{"qwen"},
		SkipPermissions: []string{"--yolo"},
		SkipEquivalents: []string{"-y", "--approval-mode=yolo"},
		Continue:        []string{"--continue"},
		Resumes:         []string{"--continue", "-c", "--resume", "-r", "--resume="},
		Source:          "verified against qwen 0.29.7 --help (-y/--yolo, --approval-mode yolo, -c/--continue, -r/--resume); started and restored under hv. Behaviour past provider setup not exercised.",
	},
}

// All returns the built-in agents, Claude Code first.
func All() []Agent { return slices.Clone(builtins) }

// registry is the bundled harness manifests, loaded once. A manifest that
// fails to load costs only itself (harness.Load keeps the others).
var registry = sync.OnceValue(func() *harness.Registry {
	reg, _ := harness.Load()
	return reg
})

// Registry exposes the shared harness registry, for code that wants manifest
// facts about an agent hv already identified.
func Registry() *harness.Registry { return registry() }

// Lookup finds an agent by name, harness id, harness alias or executable,
// case-insensitively. A bundled harness this table has no entry for is still
// found, with what its manifest says: how to start it and, where the manifest
// knows one, how to continue it. Such an agent has no skip-permissions flag.
func Lookup(name string) (Agent, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return Agent{}, false
	}
	for _, a := range builtins {
		if a.Name == n || a.Harness == n || slices.Contains(a.Exe, n) {
			return a, true
		}
	}
	id, ok := harness.BundledCanonical(n)
	if !ok {
		if reg := registry(); reg != nil {
			if m, _, found := reg.Resolve(n); found {
				id, ok = m.ID, true
			}
		}
	}
	if !ok {
		return Agent{}, false
	}
	for _, a := range builtins {
		if a.Harness == id {
			return a, true
		}
	}
	return fromManifest(id)
}

// fromManifest builds an Agent for a bundled harness hv has no entry for.
func fromManifest(id string) (Agent, bool) {
	reg := registry()
	if reg == nil {
		return Agent{}, false
	}
	m := reg.Lookup(id)
	if m == nil {
		return Agent{}, false
	}
	a := Agent{
		Name: id, Display: m.DisplayName, Harness: id,
		Exe:    []string{m.Command()},
		Source: "harness manifest " + id + " only",
	}
	if len(m.Resume.Continue) > 0 {
		a.Continue = []string{m.Resume.Continue[0]}
		a.Resumes = slices.Clone(m.Resume.Continue)
	}
	return a, true
}

// ExeBase reduces a program path to the bare name the table uses:
// `C:\Users\me\AppData\npm\codex.cmd` → "codex".
func ExeBase(arg0 string) string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(arg0, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// ForCommand reports which agent a command starts, judged by its program alone.
// It is deliberately strict: a command run through a wrapper (`npx`, `wsl`, a
// shell) is not the agent's own command line, so its arguments cannot be
// edited as if it were.
func ForCommand(argv []string) (Agent, bool) {
	if len(argv) == 0 {
		return Agent{}, false
	}
	base := ExeBase(argv[0])
	if base == "" {
		return Agent{}, false
	}
	for _, a := range builtins {
		if slices.Contains(a.Exe, base) {
			return a, true
		}
	}
	return Agent{}, false
}

// Identify names the agent a command line runs, including through an
// interpreter or package runner the harness manifests recognise (`node
// .../@google/gemini-cli/...`). It is for labels and state, never for editing
// the command: use ForCommand for that.
func Identify(argv []string) (Agent, bool) {
	if a, ok := ForCommand(argv); ok {
		return a, true
	}
	reg := registry()
	if reg == nil || len(argv) == 0 {
		return Agent{}, false
	}
	id, ok := reg.Identify(ExeBase(argv[0]), argv, "")
	if !ok {
		return Agent{}, false
	}
	return Lookup(id)
}

// Label is the short name the Console shows for a harness id: "codex",
// "gemini". An id hv has no entry for is shown as itself.
func Label(harnessID string) string {
	if harnessID == "" {
		return ""
	}
	for _, a := range builtins {
		if a.Harness == harnessID {
			return a.Name
		}
	}
	return harnessID
}

// ReservedForPane uses a live harness ID when available and otherwise
// identifies the pane's launch command, including interpreter wrappers.
// Unknown agents and those without a verified list reserve no keys.
func ReservedForPane(harnessID string, argv []string) []input.ReservedKey {
	var a Agent
	if harnessID != "" {
		a, _ = Lookup(harnessID)
	} else {
		a, _ = Identify(argv)
	}
	return slices.Clone(a.ReservedKeys)
}

// Installed returns the built-in agents whose executable lookPath finds, in
// table order. A nil lookPath uses exec.LookPath.
func Installed(lookPath func(string) (string, error)) []Agent {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	var out []Agent
	for _, a := range builtins {
		for _, exe := range a.Exe {
			if _, err := lookPath(exe); err == nil {
				out = append(out, a)
				break
			}
		}
	}
	return out
}

// Executables lists every executable name in the table, for process-name
// pre-filters.
func Executables() []string {
	var out []string
	for _, a := range builtins {
		out = append(out, a.Exe...)
	}
	return out
}

// HasSkip reports whether cmd already turns this agent's prompts off.
func (a Agent) HasSkip(cmd []string) bool {
	if len(cmd) < 2 {
		return false
	}
	known := slices.Concat(a.SkipPermissions, a.SkipEquivalents)
	for i := 1; i < len(cmd); i++ {
		arg := cmd[i]
		if arg == "--" {
			return false
		}
		if slices.Contains(known, arg) {
			return true
		}
		// "--approval-mode yolo" is the same flag as "--approval-mode=yolo".
		if i+1 < len(cmd) && slices.Contains(known, arg+"="+cmd[i+1]) {
			return true
		}
	}
	return false
}

// WithSkipPermissions returns cmd with the agent's skip-permissions flag added,
// unless it is already there or the agent has none.
func (a Agent) WithSkipPermissions(cmd []string) []string {
	out := slices.Clone(cmd)
	if len(a.SkipPermissions) == 0 || len(out) == 0 || a.HasSkip(out) {
		return out
	}
	return append(out, a.SkipPermissions...)
}

// StripSkipPermissions removes the agent's own skip-permissions arguments, so a
// switch turned off really is off for a command that was built with it on.
func (a Agent) StripSkipPermissions(cmd []string) []string {
	if len(a.SkipPermissions) == 0 || len(cmd) <= len(a.SkipPermissions) {
		return slices.Clone(cmd)
	}
	out := []string{cmd[0]}
	for i := 1; i < len(cmd); i++ {
		if hasPrefixArgs(cmd[i:], a.SkipPermissions) {
			i += len(a.SkipPermissions) - 1
			continue
		}
		out = append(out, cmd[i])
	}
	return out
}

func hasPrefixArgs(s, p []string) bool {
	return len(s) >= len(p) && slices.Equal(s[:len(p)], p)
}

// resumes reports whether cmd already reopens a conversation.
func (a Agent) resumes(cmd []string) bool {
	for i, arg := range cmd[1:] {
		for _, r := range a.Resumes {
			switch {
			case strings.HasSuffix(r, "="):
				if strings.HasPrefix(arg, r) {
					return true
				}
			case !strings.HasPrefix(r, "-"):
				// A subcommand counts only where a subcommand goes.
				if i == 0 && arg == r {
					return true
				}
			case arg == r:
				return true
			}
		}
	}
	return false
}

// Resume is how one command is brought back by `hv restore`.
type Resume struct {
	// Command is what to run.
	Command []string
	// Continues is true when Command reopens a conversation rather than
	// starting fresh.
	Continues bool
	// Verified is true when hv checked that a conversation exists to reopen,
	// so Command will not fail for want of one. When Continues is set and
	// Verified is not, Fallback is the fresh start to use if it does.
	Verified bool
	Fallback []string
}

// ResumeFor plans how to bring back cmd, last run in dir. A command that is
// not a known agent's, or whose agent has no continue form, comes back as it
// was. Another agent's continue flag is never applied: the plan is built from
// the entry for the program the command runs.
func ResumeFor(cmd []string, dir string) Resume {
	plain := Resume{Command: slices.Clone(cmd)}
	a, ok := ForCommand(cmd)
	if !ok || len(a.Continue) == 0 || a.resumes(cmd) {
		return plain
	}
	if a.ContinueAfter != "" && (len(cmd) < 2 || cmd[1] != a.ContinueAfter) {
		return plain
	}
	verified := false
	if a.History != nil {
		has, known := a.History(dir)
		if known && !has {
			return plain
		}
		verified = known && has
	}
	var next []string
	if a.ContinueSub {
		next = append([]string{cmd[0]}, a.Continue...)
		next = append(next, a.carried(cmd[1:])...)
	} else {
		next = append(slices.Clone(cmd), a.Continue...)
	}
	r := Resume{Command: next, Continues: true, Verified: verified}
	if !verified {
		r.Fallback = slices.Clone(cmd)
	}
	return r
}

// ResumeSession plans how to bring back cmd, last run in dir, when the
// conversation it was in is known: the agent's resume-by-id arguments with
// that id, replacing any resume or continue the command already had (a command
// restored once before says `--continue` or names an older conversation).
//
// Everything else is ResumeFor: an empty or odd-looking id, an agent with no
// resume-by-id form, or a conversation hv can see is not saved for dir (asking
// to resume it would open the pane already dead).
func ResumeSession(cmd []string, dir, id string) Resume {
	a, ok := ForCommand(cmd)
	if !ok || len(a.ResumeID) == 0 || !plausibleSessionID(id) {
		return ResumeFor(cmd, dir)
	}
	verified := false
	if a.SessionHistory != nil {
		has, known := a.SessionHistory(dir, id)
		if known && !has {
			return ResumeFor(cmd, dir)
		}
		verified = known && has
	}
	base := a.withoutResume(cmd)
	next := append(slices.Clone(base), a.ResumeID...)
	next = append(next, id)
	r := Resume{Command: next, Continues: true, Verified: verified}
	if !verified {
		r.Fallback = base
	}
	return r
}

// plausibleSessionID accepts the ids agents use (UUIDs, short hex, slugs) and
// nothing that could be read as a flag or carry a path.
func plausibleSessionID(id string) bool {
	if id == "" || len(id) > 128 || id[0] == '-' {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// withoutResume is cmd with the arguments that reopen a conversation taken
// out, the value of a flag in ResumeValue included. A value is one that does
// not start with "-": `--resume` alone opens a picker.
func (a Agent) withoutResume(cmd []string) []string {
	if len(cmd) == 0 {
		return nil
	}
	out := []string{cmd[0]}
	for i := 1; i < len(cmd); i++ {
		arg := cmd[i]
		if arg == "--" {
			return append(out, cmd[i:]...)
		}
		drop := false
		for _, r := range a.Resumes {
			if !strings.HasPrefix(r, "-") {
				continue // a subcommand; not one ResumeID is used with
			}
			if strings.HasSuffix(r, "=") && strings.HasPrefix(arg, r) || arg == r {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, arg)
			continue
		}
		if slices.Contains(a.ResumeValue, arg) && i+1 < len(cmd) && !strings.HasPrefix(cmd[i+1], "-") {
			i++
		}
	}
	return out
}

// carried is the part of the original arguments a continue subcommand takes:
// what the harness manifest's [resume] keep lists allow, or, with no such list,
// only the agent's own skip-permissions flags.
func (a Agent) carried(args []string) []string {
	if reg := registry(); reg != nil {
		if m := reg.Lookup(a.Harness); m != nil && (len(m.Resume.KeepFlags) > 0 || len(m.Resume.KeepOptions) > 0) {
			return m.Resume.Keep(args)
		}
	}
	var out []string
	for i := 0; i < len(args); i++ {
		if hasPrefixArgs(args[i:], a.SkipPermissions) {
			out = append(out, a.SkipPermissions...)
			i += len(a.SkipPermissions) - 1
		}
	}
	return out
}

// ContinuesLatest reports whether cmd reopens its folder's most recent
// conversation rather than a named one: the agent's Continue arguments
// (`claude --continue`, `codex resume --last`), or a one-flag Continue's short
// spelling where the agent lists it (`claude -c`). Two such commands in one
// folder reopen the same conversation.
func ContinuesLatest(cmd []string) bool {
	a, ok := ForCommand(cmd)
	if !ok || len(a.Continue) == 0 || len(cmd) < 2 {
		return false
	}
	args := cmd[1:]
	if a.ContinueSub {
		return hasPrefixArgs(args, a.Continue)
	}
	for i := range args {
		if args[i] == "--" {
			return false
		}
		if hasPrefixArgs(args[i:], a.Continue) {
			return true
		}
		if len(a.Continue) == 1 && args[i] == "-c" && slices.Contains(a.Resumes, "-c") {
			return true
		}
	}
	return false
}

// FreshCommand is cmd starting a new conversation: cmd without the arguments
// that reopen one. ok is false when hv cannot take them out cleanly (a
// subcommand-style continue it does not recognise), so the caller does not
// start something it cannot describe.
func FreshCommand(cmd []string) ([]string, bool) {
	a, ok := ForCommand(cmd)
	if !ok || len(cmd) < 2 || !a.resumes(cmd) {
		return slices.Clone(cmd), len(cmd) > 0
	}
	if a.ContinueSub {
		if hasPrefixArgs(cmd[1:], a.Continue) {
			return append([]string{cmd[0]}, cmd[1+len(a.Continue):]...), true
		}
		return nil, false
	}
	out := a.withoutResume(cmd)
	if a.resumes(out) {
		return nil, false
	}
	return out, true
}
