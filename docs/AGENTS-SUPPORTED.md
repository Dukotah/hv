# Supported coding agents

hv runs any command in a pane, so any CLI works as a plain pane. For the agents
below it also knows how to start them, read their state, turn their permission
prompts off on request, and bring their conversation back after a restart.

## Using another agent

```json
{
  "agent": "codex",
  "skip_permissions": true,
  "agents": {
    "review": {"command": ["claude", "--permission-mode", "plan"]},
    "mine":   {"command": ["my-agent", "--fast"], "skip_permissions_args": ["--auto"]}
  }
}
```

- `"agent"` picks the agent new panes run: a built-in name below, or a key of
  `"agents"`. Without it, the older `"command"` key (or `claude`) is used, so
  existing config files work unchanged. `$HV_AGENT` sets it per shell;
  `$HV_COMMAND` still wins over both.
- `"agents"` defines your own, or changes a built-in one's command. The program
  a command runs decides which built-in it is: `review` above is Claude Code,
  with Claude Code's skip flag and resume. A program hv does not know is a
  plain pane; give it `skip_permissions_args` if it has a no-prompts flag.
- `"skip_permissions"` adds each agent's **own** flag, and adds nothing to an
  agent hv knows no flag for. Claude's flag never reaches another CLI.
- `hv new -agent gemini`, `hv open api -agent codex`.
- In the Console, `n` then `enter` starts the default agent, as before. When more
  than one agent is installed, `tab` / `shift+tab` in that box cycles through
  them. Only agents whose program is on `PATH` (and your own) are offered.
- `hv config` lists the agents found on this machine and the command each runs.
- Rows in the Console carry the agent's short name: `api · codex`.

## Support matrix

**Measured** means run against the real CLI on hv's development machines.
**Docs** means taken from the agent's `--help` or documentation, or from the
tuios harness manifest, but not run here. Every non-Claude row is Docs: those
CLIs were not installed where this was written. The flags were checked against
two sources where two exist (the harness manifests and the vendor docs); a test
(`TestSkipFlagsAgreeWithTheManifests`) keeps them in agreement.

| Agent | `-agent` name | Launch | State (screen rules) | Skip permissions | Resume on restore | Hooks |
| --- | --- | --- | --- | --- | --- | --- |
| Claude Code | `claude` | Measured | Measured: working, needs input, idle | `--dangerously-skip-permissions` (Measured) | `--continue`, only if a conversation exists on disk (Measured) | `hv hooks install` (Measured) |
| Codex CLI | `codex` | Docs | Docs: working, needs input, idle, limit | `--dangerously-bypass-approvals-and-sandbox` | `codex resume --last`, only if a rollout for the folder exists; keeps the flags `resume` accepts | none |
| Gemini CLI | `gemini` | Docs | Docs: working, needs input, idle | `--approval-mode=yolo` | `--resume latest`, falls back to a fresh start if it exits at once | none |
| OpenCode | `opencode` | Docs | Docs: working, needs input, idle | none known (set in its config) | `--continue`, with fallback | none |
| Aider | `aider` | Docs | none: its manifest has no screen rules | `--yes-always` | `--restore-chat-history`, only if `.aider.chat.history.md` exists | none |
| Cursor CLI | `cursor` (`cursor-agent`) | Docs | Docs: working, needs input (no idle rule) | `--force` | `cursor-agent resume`, with fallback | none |
| GitHub Copilot CLI | `copilot` | Docs | Docs: working, needs input (no idle rule) | `--allow-all` | `--continue`, with fallback | none |
| Amp | `amp` | Docs | Docs: working, needs input | `--dangerously-allow-all` | none: relaunched fresh | none |
| goose | `goose` (runs `goose session`) | Docs | Docs: working, needs input (no idle rule) | none known (`GOOSE_MODE` in its config) | `goose session --resume`, with fallback | none |
| Qwen Code | `qwen` | Docs | Docs: working, needs input, idle | `--yolo` | `--continue`, with fallback | none |

Any other agent the bundled tuios manifests know (crush, droid, kimi, kiro, ...)
can be started by name (`hv new -agent crush`) and is identified and classified
by its manifest, with no skip flag and a plain relaunch on restore.

Notes on the columns:

- **State.** Every agent in an hv pane is identified from the process table and
  its screen is read with its own manifest's rules, so the Console says working /
  waiting on you / idle for it the way it does for Claude Code. An agent whose
  manifest has no idle rule shows as "unknown" between turns rather than "idle".
  The join from the process to its pane walks up the process tree, so an agent
  started through a launcher (`codex.cmd` on Windows, node for npm installs, a
  shell inside the pane) is still recognised as the pane's.
- **Agents hv does not own** (started in another terminal) are found the same
  way on Linux and on Windows. On Windows, node-based agents (Gemini, Qwen,
  Copilot, Amp) are told apart by asking the kernel for node's command line.
  Their state needs a screen, which hv has only for its own panes.
- **Resume.** `hv restore` and `hv restart` relaunch each pane with the program
  it was running. Where hv can see an agent's saved conversations (Claude Code,
  Codex, Aider) it continues only one that exists. Where it cannot, it continues
  and watches the agent for three seconds; if it exits, the pane is replaced by
  a fresh start. A pane started through a wrapper (`npx`, `wsl`, a shell) comes
  back exactly as it was. A shell pane in which you started an agent by hand
  comes back as the shell.
- **Hooks.** Only Claude Code has an `hv hooks install`. The other agents get
  their state from the screen alone.

## Adding an agent

One entry in `internal/hv/agents/agents.go`:

```go
{
	Name: "myagent", Display: "My Agent", Harness: "myagent", // a tuios manifest id
	Exe:             []string{"myagent"},                     // what is on PATH
	SkipPermissions: []string{"--no-confirm"},                // only if documented
	Continue:        []string{"--continue"},                  // only if documented
	Resumes:         []string{"--continue", "--resume"},      // flags that already resume
	Source:          "myagent --help 1.2; not measured",
},
```

Then run `go test ./internal/hv/agents/`: it fails if the harness id is not a
bundled manifest, if the manifest does not recognise the program, or if the skip
flag disagrees with the manifest. Add a row to `TestResumeFor` and
`TestWithSkipPermissions`, and a line to the matrix above saying how you know.
If the agent has no tuios manifest yet, it still launches and resumes; state
detection needs a manifest upstream in tuios.dev/harness. Leave a flag empty
rather than guess it: a wrong flag stops the agent from starting.
