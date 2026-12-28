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

Each cell says how far it is known to be true:

- **verified** (with the version): run against the real CLI under hv, on Linux
  (WSL2), and the behaviour seen.
- **help-verified**: the flag or form is in the real CLI's own `--help` (which
  outranks its docs), and the CLI accepted it under hv, but what it does past a
  login was not exercised: the non-Claude CLIs were installed with no account.
- **from docs**: from the vendor's docs or the tuios harness manifest only.

Only Claude Code has been driven through real turns. For every other agent the
first screen it shows with no account is verified (and is a test fixture), and
the working / idle / approval rules past login are still the manifest's, from
docs. `TestSkipFlagsAgreeWithTheManifests` keeps the skip flags in agreement with
the manifests.

| Agent | `-agent` name | Launch and identification | First screen (no account) | Rules past login | Skip permissions | Resume on restore | Hooks |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Claude Code | `claude` | verified | verified | verified: working, needs input, idle | `--dangerously-skip-permissions`, verified | `--resume <id>` when hv's hooks name the conversation the agent was in (help-verified), else `--continue`; either only if the conversation exists on disk; `--continue` verified | `hv hooks install`, verified |
| Codex CLI | `codex` | verified, codex-cli 0.175.0 (npm: node `codex.js` → native `codex`) | verified: sign-in chooser reads needs input | from docs: working, needs input, idle, limit | `--dangerously-bypass-approvals-and-sandbox`, help-verified | `codex resume --last`, only if a rollout for the folder exists (none: started fresh, verified); the resume itself help-verified | none |
| Gemini CLI | `gemini` | verified, 0.72.1 (npm: node → node relaunch) | verified: folder-trust, then sign-in chooser; both read needs input | from docs: working, needs input, idle | `--approval-mode=yolo`, help-verified | `--resume latest`, help-verified (accepted; it stops at sign-in first) | none |
| OpenCode | `opencode` | verified, 1.19.6 (npm: native `opencode-ai/bin/opencode.exe`, same name on Linux) | verified: its prompt, read as idle (it offers a free model with no account) | from docs: working, needs input | `--auto`, help-verified (shows as "Build auto") | `--continue`, help-verified | none |
| Aider | `aider` | verified, 0.86.2 (uv tool: python running `aider`) | verified: the OpenRouter yes/no question, and with `--yes-always` the browser sign-in; both read needs input | none: no rules past login | `--yes-always`, help-verified (note: it also answers "log in to OpenRouter?" yes) | `--restore-chat-history`, verified (Aider writes the history file at start) | none |
| Cursor CLI | `cursor` (`cursor-agent`) | verified, 2026.12.04-3564be9 (cursor.com/install: a bundled node named `cursor-agent`) | verified: "Press any key to log in" reads needs input | from docs: working, needs input (no idle rule) | `--force`, help-verified | `cursor-agent resume`; signed out it exits 1 and hv's fallback starts it fresh, verified | none |
| GitHub Copilot CLI | `copilot` | verified, 1.0.123 (npm: node loader → native `copilot`) | verified: folder-trust reads needs input | from docs: working, needs input (no idle rule) | `--allow-all`, help-verified | `--continue`, help-verified | none |
| Amp | `amp` | verified, 0.0.1796760038 (npm: native `@ampcode/cli/bin/amp.exe`) | verified: "log in to Amp?" reads needs input | from docs: working, needs input | `--dangerously-allow-all`, verified accepted (hidden from `--help`; amp refuses unknown options) | `amp threads continue --last`; signed out it exits 1 and hv's fallback starts it fresh, verified | none |
| goose | `goose` (runs `goose session`) | verified, 1.62.0 (download_cli.sh: native, `~/.local/bin`) | verified: the usage-data question reads needs input | from docs: working, needs input (no idle rule) | none: no flag in `--help` (`GOOSE_MODE` in its config) | `goose session --resume`, help-verified | none |
| Qwen Code | `qwen` | verified, 0.29.7 (npm: node `cli-entry.js`) | verified: provider chooser reads needs input | from docs: working, needs input, idle | `--yolo`, help-verified | `--continue`, help-verified | none |

The first screens are fixtures in `internal/fleet/testdata/screens` (plain, and
the `-ansi` capture next to each). Where the bundled tuios manifest had no rule
for one, hv carries its own in `internal/fleet/manifests` (harness format,
consulted only when the bundled rules have no opinion, and meant for upstream).

### How this was verified, and how to finish a row

Each CLI was installed into a throwaway prefix with a throwaway `HOME`, and run
against a separate test daemon so no real agent or account was involved:

```sh
export HOME=/tmp/clis/home HV_INSTANCE=verify HV_CONFIG=/tmp/verify/config.json \
       HV_HOOK_STATE_DIR=/tmp/verify/hooks HV_ROSTER_DIR=/tmp/verify/roster
npm install --prefix /tmp/clis <package>; export PATH=/tmp/clis/node_modules/.bin:$PATH
<cli> --help                     # every flag in the table must be here (or be accepted)
echo '{"skip_permissions": true}' > $HV_CONFIG
hv new -d -agent <name> -dir <a git repo>
hv status -json; hv peek <name>; hv peek -ansi <name>
hv restart -y; hv status -json   # which command came back, and does it run
hv kill-daemon
```

With an account, a contributor can finish a row: sign in, give the agent a
task, and capture with `hv peek` and `hv peek -ansi` the working screen, an
approval prompt, and the idle prompt after the turn. Add each under
`internal/fleet/testdata/screens` as `<harness>-<version>-<what>.txt` (with a
`# harness:` / `# want:` / `# how:` header) and its `.ansi`; the table test
reads every file there. Then check `hv restart -y` continues the conversation,
and change the cells above from help-verified / from docs to verified.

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
  Copilot's loader) are told apart by asking the kernel for node's command
  line; Codex, Copilot, OpenCode and Amp also run a native binary of their own
  name under the npm `.cmd` launcher. Their state needs a screen, which hv has
  only for its own panes. goose on Windows is found where its
  PowerShell installer puts it (`%USERPROFILE%\.local\bin\goose.exe`), which is
  covered by a test and has not been run against a live goose there. Its Git Bash installer uses
  `%USERPROFILE%\goose` instead, which the process scan does not match, because
  the name alone is not enough: the pressly/goose migration tool has it too
  (`hv status` still names a goose pane hv started, from its own agent table).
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

One entry in `internal/agents/agents.go`:

```go
{
	Name: "myagent", Display: "My Agent", Harness: "myagent", // a tuios manifest id
	Exe:             []string{"myagent"},                     // what is on PATH
	SkipPermissions: []string{"--no-confirm"},                // only if documented
	Continue:        []string{"--continue"},                  // only if documented
	Resumes:         []string{"--continue", "--resume"},      // flags that already resume
	Source:          "verified against myagent 1.2 --help",
},
```

Then run `go test ./internal/agents/`: it fails if the harness id is not a
bundled manifest, if the manifest does not recognise the program, or if the skip
flag disagrees with the manifest. Add a row to `TestResumeFor` and
`TestWithSkipPermissions`, and a line to the matrix above saying how you know.
If the agent has no tuios manifest yet, it still launches and resumes; state
detection needs a manifest upstream in tuios.dev/harness. Leave a flag empty
rather than guess it: a wrong flag stops the agent from starting.
