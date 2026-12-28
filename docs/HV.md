# `hv` — the terminal multiplexer for a fleet of coding agents

`hv` finds every Claude Code session on this machine and ranks them by whether one
is waiting on you, so the agent sitting on an unanswered question is the first
thing on the screen. It also owns panes of its own: a daemon runs the agents, your
terminal is only a window onto them, and closing that window — or crashing it, or
shutting the lid — leaves every agent running exactly where it was.

---

## Install

Requirements: Go 1.26+, and the `claude` CLI on your `PATH` (that is how sessions
are discovered and started). Linux, WSL and native Windows (PowerShell,
Windows Terminal) are supported; macOS builds but has not been run.

Prebuilt (no Go needed; the download is checked against the release's
`checksums.txt` before it is installed):

```sh
curl -fsSL https://raw.githubusercontent.com/Dukotah/hv/main/scripts/install.sh | sh   # Linux, macOS, WSL
```

```powershell
irm https://raw.githubusercontent.com/Dukotah/hv/main/scripts/install.ps1 | iex       # Windows
```

`install.sh` puts `hv` in `$HV_INSTALL_DIR` (default `~/.local/bin`);
`install.ps1` puts `hv.exe` and `hv-awake.exe` in `$HOME\bin` and adds it to your
PATH. Set `HV_VERSION=v0.1.0` for a specific release. Neither restarts a running
daemon; `hv version` says whether it is on the build you just installed.

With Go:

```sh
go install github.com/Dukotah/hv/cmd/hv@latest     # anywhere Go is installed
```

From a checkout:

```sh
go build -o ~/bin/hv ./cmd/hv              # Linux, macOS, WSL
pwsh scripts\install-hv.ps1                # Windows: builds, installs, adds it to PATH
```

Then:

```sh
hv                 # the Console: every agent, and which are waiting on you
hv open            # list your projects; `hv open <name>` puts an agent in one
hv hooks install   # optional: exact agent state instead of a guess
```

`tmux` is optional — without it, interactive sessions other terminals own are
listed but cannot be jumped to. Under WSL, also build the keep-awake helper for
Windows; see [Keep-awake](#keep-awake) for why it is not optional there.

```sh
GOOS=windows GOARCH=amd64 go build -o /mnt/c/Users/<you>/bin/hv-awake.exe ./cmd/hv-awake
export HV_AWAKE_HELPER=/mnt/c/Users/<you>/bin/hv-awake.exe
```

### Shell completion

`hv completion <shell>` prints a completion script: subcommands complete, and
so do agent names for `attach`, `kill`, `status`, `peek`, `send` and `wait`
(asked from `hv ls`, which never starts a daemon). Install it once per shell:

```sh
# bash: load it now, or install it for every shell
source <(hv completion bash)
hv completion bash > ~/.local/share/bash-completion/completions/hv

# zsh: write it into fpath as _hv; its #compdef line registers it
hv completion zsh > "${fpath[1]}/_hv"

# fish
hv completion fish > ~/.config/fish/completions/hv.fish
```

```powershell
# PowerShell: append to your profile ($PROFILE), or load it in this session
hv completion powershell | Out-String | Invoke-Expression
```

## Projects and configuration

`o` in the Console — or `hv open` from a shell — lists every git repository under
your project roots, most recently touched first. Type to narrow it, `enter` to go:
if an agent is already running in that project you land in it, and if not one is
started there. The session is named after the directory, which is how `hv` knows
the two are the same thing.

With no configuration `hv` looks in your home directory and the usual places
under it (`projects`, `dev`, `src`, `code`, `repos`, `work`, `git`, `source`), two
levels deep. To point it elsewhere, or to run a different agent in new panes,
write a config file — `hv config` prints its path and what is in effect:

```json
{
  "project_roots": ["C:\\Users\\me\\projects", "D:\\work"],
  "command": ["claude"],
  "worktree_dir": ".hv/worktrees"
}
```

`$HV_PROJECTS` (a path list) and `$HV_COMMAND` do the same per shell.

Codex, Gemini CLI, OpenCode, Aider, Cursor, Copilot, Amp, goose and Qwen Code work too (`"agent": "codex"`, `hv new -agent gemini`, `tab` in the `n` box): see [AGENTS-SUPPORTED.md](AGENTS-SUPPORTED.md).

### Notifications

hv tells you when an agent starts waiting on you, so you do not have to keep
looking:

```json
{
  "notify": "desktop",
  "notify_finished": true
}
```

| Key | Values | Default | What it does |
| --- | --- | --- | --- |
| `notify` | `off`, `bell`, `desktop`, `both` | `desktop` | `desktop` is a notification from the operating system; `bell` rings the terminal the Console runs in. |
| `notify_finished` | `true`, `false` | `true` | also notify when a working agent finishes its turn, not only when it asks you something. |

`$HV_NOTIFY` overrides `notify` for one shell. The `,` settings screen has a
switch for each (Desktop notifications, Terminal bell, Notify when an agent
finishes). A value that is not one of the four is reported in the daemon log
and read as the default.

**Why `desktop` is the default.** A notification exists to reach you when you
are not looking at hv. Only a desktop notification does that: the bell rings
in a terminal that may be minimised or on another desktop, and when no Console
is open there is no terminal to ring at all. It is also the quieter of the two
— the operating system's own Do Not Disturb and per-app settings apply to it,
and the rules below keep it rare. `bell` is there for SSH sessions and for
people who would rather have their terminal flash than a toast.

**What notifies, and what does not.** Only a change notifies: an agent going
from working to waiting on you (or, with `notify_finished`, from working to
finished). An agent that was already waiting when hv started does not; the
agent open in front of you in the Console does not; and one agent notifies at
most once in two minutes however often it flips between asking and working.

**Who sends it.** While a Console is open, the Console does: it knows which
agent is in front of you, it can ring the bell, and it sees every agent the
scan finds. When no Console is open, the daemon does, for the agents it runs
(the ones you started with `hv`), reading them exactly as `hv status` does —
agents started outside hv are only notified about while a Console is open.
The Console says so when it connects, and the daemon stays quiet while it is
there; an older Console does not, so a new daemon notifies for it.

On Windows the notification is a toast shown through Windows PowerShell (it is
labelled "Windows PowerShell"); under WSL hv reaches the same toast through
`powershell.exe`. On Linux it uses `notify-send` and on macOS `osascript`; with
none of these, the Console says so once and rings the bell instead.

**When a notification cannot be shown.** If the notifier fails (PowerShell
refuses the toast, `notify-send` has no notification daemon to talk to), hv
does not go quiet about it. The first failure is logged at warning level once
— in the daemon's log (`daemon.log` in hv's cache directory), whichever of the
Console or the daemon was sending — and not again until a notification has
been shown. While the Console is the sender its status line says so, and the
`,` settings screen shows the last failure under the switches. `hv config`
prints it on its `notifications:` line:

```text
notifications: desktop — last send failed: notify: notify-send: exit status 1: … (3m ago, sent by the daemon)
```

The failure is kept in `notify-failed.json` in hv's cache directory (with the
instance name in it under `$HV_INSTANCE`); the next notification that is shown
removes it, and deleting it by hand loses nothing.

**A very short turn can finish between checks.** The Console and daemon check every
two seconds. With hooks installed, a prompt and its Stop reported between
checks can trigger a single "finished" notification even if both checks see
an idle agent. Without that evidence, a turn that starts and finishes between
checks still goes unnoticed. A question still waiting at the next check is
always caught.

## Commands and flags

This table is what `cmd/hv` dispatches. Anything not listed here does not exist
yet; `hv -h` is the authority if the two ever disagree. Every command's usage,
flags and exit codes, generated from the code, are in [CLI.md](CLI.md);
`hv help <command>` prints the same at the terminal.

| Invocation | What it does |
| --- | --- |
| `hv` | the console. Needs a real terminal; in a pipe it exits with Bubble Tea's TTY error. |
| `hv -once` | print the ranked Inbox once, as aligned text, and exit. |
| `hv -json` | print the ranked Inbox as JSON and exit. |
| `hv -poll <n>` | console refresh interval in seconds (default `2`). |
| `hv -timeout <d>` | budget for one discovery scan in `-once`/`-json` (default `10s`). |
| `hv open` | list the projects `hv` can see. |
| `hv open <name>` | attach to the agent in that project, starting one if there is none. An ambiguous name lists the candidates and opens nothing. |
| `hv config` | print the config file's path and the settings in effect. A file that could not be loaded is marked not in use. The `notifications:` line says when the last desktop notification could not be shown. |
| `hv doctor [-json]` | check everything `hv` depends on — the daemon's version and control channel, the config file, Claude Code's hooks, the agent CLIs, the cache directory, keep-awake, the terminal, WSL, notifications and the restore list — and print each as `✓`, `!` or `✗` with the command that fixes it. Only looks: it never starts, stops or upgrades a daemon and never edits a setting. Exit `0` when nothing is `✗`, `1` otherwise. |
| `hv version [-json]` | this build's version, commit, date, Go version and platform, and whether a running daemon is the same build (never starts one). Also `hv --version`, `hv -v`. |
| `hv help [command]` | the short version of this table, or one command's usage, flags, examples and exit codes (also `hv <command> -h` and `--help`). |
| `hv new [-- cmd ...]` | start a daemon-owned session and attach to it. No command means the agent (`claude`). |
| `hv new -name <n>` | name it, so `hv attach <n>` works. Default: the directory's base name. |
| `hv new -dir <d>` | where the first pane starts (default: cwd). |
| `hv new -d` | create the session and do **not** attach. Prints `<id>\t<name>`. |
| `hv new -cols/-rows <n>` | initial grid. Default: the size of the terminal you are in. At most 2048 each: the daemon refuses a larger viewport rather than allocate a grid that size. |
| `hv new -worktree [name]` | start the agent in a new git worktree of this repository, on a new branch `hv/<name>` (see [Several agents in one repository](#several-agents-in-one-repository-worktrees)). Without a name hv picks a free one from `-name`, `-agent` or the command. |
| `hv new -worktree <name> -reuse` | start in the hv worktree of that name, or check out the existing `hv/<name>` branch, instead of refusing. |
| `hv ls` | list daemon-owned sessions, with a STATUS column: `running`, or how the agent ended — `finished: exit 0`, `failed: exit 3`, `failed: signal: killed`. Never starts a daemon: asking what runs must not change what runs. |
| `hv attach [name\|id]` | attach the console to one. No argument attaches the only session; with several it opens the Console to pick from (in a script it lists them and exits `1`). |
| `hv ack <agent>` | set an agent aside until its state changes. `<agent>` is an id from `hv -json` (or a unique start of one, like `pid:1234`), a name, or an hv session. |
| `hv snooze <agent> [duration]` | set it aside for `duration` (default `1h`, e.g. `15m`), or until its state changes. With no agent: list what is set aside. |
| `hv unsnooze <agent>` / `-all` | put it (or every one) back in the list. |
| `hv kill <name\|id>...` | end a session and its panes. Takes an explicit target; there is no `--all`. An agent's worktree is kept, and `hv kill` says how to remove it. |
| `hv worktree ls [-dir d] [-json]` | the worktrees hv made in this repository: branch, the agent working in it, and what removing it would lose. |
| `hv worktree rm <name>... [-force] [-dir d]` | remove one. Refuses while an agent works in it (exit `4`), and on uncommitted changes or commits no other branch has unless `-force`. |
| `hv record start <name\|id> [-o file.cast]` | record the agent's pane to an asciicast v2 file, in the daemon, until stopped or the agent exits (see [Recording an agent's pane](#recording-an-agents-pane)). Never starts a daemon. |
| `hv record stop <name\|id>` | stop it, and print the file, its size and any gaps. Exit `3` when the agent is not being recorded. |
| `hv record ls [-json]` | the recordings in progress, and where a recording without `-o` goes. |
| `hv replay <file.cast> [-speed n] [-idle-limit d]` | play a recording in this terminal: `-speed 4` is four times as fast, `-idle-limit 2s` cuts every pause to at most two seconds. Also `hv play`. |
| `hv kill-daemon [-f]` | stop the daemon. Refuses while any session is alive unless forced. |
| `hv upgrade` | reload the daemon's code **without restarting the agents in it**. On Linux, macOS and WSL the daemon execs itself and keeps its pid; on native Windows it hands its panes to a new daemon process, so the pid changes and the agents do not. A Windows daemon older than that handoff refuses and points at `hv restart`. |
| `hv restart [-y]` | stop the daemon, start this build's, and bring every agent back in its folder with its own Claude conversation (resumed by id where hv recorded it, from Claude Code's pid files or the hooks; else one agent per folder continues the latest and the others start fresh, each named). Asks first: whatever an agent is doing at that moment is interrupted. |
| `hv restore [-forget]` | bring back the agents that were running when hv last stopped without shutting them down (a reboot, a crash, `kill-daemon -f`). A split session comes back whole: every pane, in the same tree with the same ratios, focus and zoom, at the session's size. A pane that cannot come back is named with the reason (`alpha: 2 of 3 panes back`) and its siblings still come back; then the command exits `1` and keeps the list. A Claude pane whose conversation hv did not record, in a folder where another pane already continues the latest, starts fresh and is named with the reason; that counts as back. `R` in the Console does the same. |
| `hv up [-f file] [-d] [-dry-run]` | start the sessions a checked-in `hv.json` describes, in their layout, and attach to the first (see [hv up](#starting-a-day-of-work-hv-up)). Running it again starts only what is missing. `-dry-run` prints the plan and starts nothing; `-d` does not attach. A problem in the file is reported with its line and nothing starts (exit `2`); a pane that would not start exits `1`. |
| `hv up -init [-f file]` | write a starter `hv.json` from the sessions running now. Never overwrites a file. |
| `hv down [-f file] [-y]` | stop the sessions that file started, and nothing else. Asks first; `-y` does not, and without a terminal it refuses unless `-y`. |
| `hv hooks install` | teach Claude Code to report its state to `hv`. |
| `hv hooks status` | is it installed, and current? Exit `0` yes, `1` no or stale. |
| `hv hooks diff` | print a unified diff of what `install` would change in the settings file, and change nothing. |
| `hv hooks uninstall` | remove only the entries `hv` wrote. |
| `hv hooks -path <file>` | act on another settings file instead of `~/.claude/settings.json`. |
| `hv keep-awake` | report what a hold would do here. Takes no hold, changes nothing. |
| `hv keep-awake off\|on\|agents` | never hold / hold while `hv` runs / hold only while an agent works. |
| `hv keep-awake -reason <s>` | the reason recorded with the hold. |
| `hv keep-awake -helper <path>` | the Windows-side helper (also `$HV_AWAKE_HELPER`). |
| `hv keep-awake -allow-linux-under-wsl` | take a Linux hold under WSL anyway, knowing it cannot stop Windows sleeping. |
| `hv agent-hook ...` | invoked **by** Claude Code. Not for humans; always exits `0`. |
| `hv completion <shell>` | print a completion script for `powershell`, `bash`, `zsh` or `fish` (see [Shell completion](#shell-completion)). |

`hv new`, `hv attach`, `hv ls` and `hv kill` all talk to the daemon, and `hv new`
**starts one if none is running** (detached, its own process group, logging to
`<cache>/hv/daemon.log`). That autostart is deliberate: a user who has to
remember `hv daemon` first will one day start an agent in a process that dies
with the terminal and lose an hour of work to it. A session reference resolves
as exact id, then exact name, then unique prefix of either — an ambiguous prefix
is an error, because the two candidates are two live agents.

`-once` and `-json` are not conveniences: they are how `hv` is scripted and tested
without a TTY, and they work over SSH, in a cron job and inside another agent. A
good shell alias is `alias waiting='hv -once'`.

JSON fields per session: `id`, `name`, `bucket`, `state`, `why`, `cwd`, `kind`,
`pid`, `attachable`, `tmuxTarget`, `inInbox`, `worktree` (only for a session in
a worktree hv made: `name`, `branch`, `path`, `repo`, `by`, `created`), and — when a source knows when the
session entered its state (a hook's event time) — `lastChange` (RFC 3339) and
`sinceSeconds`. A one-shot scan cannot see a transition, so without hooks those
two are absent; the Console, which polls, dates every transition it sees. A
session that is set aside (see [Setting an agent aside](#setting-an-agent-aside))
has `bucket` `"set aside"` and an `aside` object: `kind` (`ack` or `snooze`),
`state` (the state it was set aside in), `at`, and for a snooze `until`.

An `id` of the form `pid:<n>@<start>` is a session found by its process; the
part after `@` is the process start time, so a pid the OS hands to another
process later is a different id. It is accepted by `hv status`, `peek`, `send`
and `wait` when it is an agent `hv` runs.

Exit codes: `0` fine, `1` a real failure, `2` a bad argument or an unknown
command or flag. `3` is **degraded** for `keep-awake` (the thing you asked for
could not be done honestly) and "cannot here" for `upgrade` on Windows; for the
agent commands it is "no such agent". The full table, and each command's own
codes, are in [CLI.md](CLI.md#exit-codes).

Environment: `HV_CONFIG` (the config file), `HV_PROJECTS` and `HV_COMMAND`
(see [Projects and configuration](#projects-and-configuration)), `HV_INSTANCE`
(a name for a second, fully separate daemon — for trying a new build without
touching the agents the real one is running), `HV_AWAKE_HELPER` (the Windows keep-awake helper),
`HV_RECORD_DIR` (where recordings go without `-o`; read by the daemon),
`HV_HOOK_STATE_DIR` (where hook state files live; default
`~/.cache/hv/agents`), `XDG_RUNTIME_DIR` (where the daemon's control socket
goes; default `$TMPDIR/hv-<uid>/hv.sock`, mode `0600` in a `0700` directory).

## The overseer

`hv overseer` opens an agent whose job is the other agents. It sees every chat on
the machine (`hv usage` shows the same list), says what needs you, and starts
agents for the work you give it. hv types a line beginning `[hv]` into it when
an agent finishes or starts waiting, so it need not poll; it never types over a
draft of yours. There is one overseer at a time, and `hv overseer` again reopens it.

| Mode | Look | Give tasks, start agents | Stop agents, answer their menus |
| --- | --- | --- | --- |
| `watch` | yes | never | never |
| `cautious` | yes | asks you | asks you |
| `semi` (default) | yes | yes | asks you |
| `auto` | yes | yes | yes |

`hv overseer mode` shows the mode and `hv overseer mode semi` sets it; so does the
last row of the Console's settings (`,`). A change applies to the next thing it
tries, with no restart. A mode hv cannot read counts as `watch`.

- hv decides, not the model: a hook answers before every call, and the MCP server
  refuses again what the mode never allows. The overseer has no shell and no file
  tools, and your own allow-lists and skip-permissions setting do not reach it.
  Choosing "don't ask again" in Claude's prompt does not loosen a mode.
- The mode limits the overseer, not the agents it gives work to. An agent with a
  shell can run any `hv` command you can, `hv overseer mode` included.
- It acts only on agents it started itself. Your own sessions, in hv or in any
  other window, it can look at and never type into or stop, whatever the mode.
- An agent it starts runs your configured command, so with "skip permission
  prompts" on, that agent runs without prompts too.
- Permission prompts stay yours. hv's `auto` would let the overseer answer
  one, but Claude itself declines to approve another agent's permission prompt:
  it tells you what is asked and what it would answer. For agents that should not
  stop to ask, start them in a permission mode of their own that you trust.
- It reads other agents' screens, and a screen can hold text somebody else wrote.
  Keep that in mind before choosing `auto`.
- It is a Claude chat, so each `[hv]` line costs a short turn. `-model` picks a
  smaller model for it.
- It needs a daemon from the same version: after updating hv, `hv restart` once.

### Talking to it from the Inbox

`` ` `` (backtick) in the Inbox opens the overseer in a panel on the right of the
list, so you can talk to it without leaving the list, which stays on screen and
keeps updating. The panel is the overseer's real pane, the same one `enter` on
its row opens: every key goes to it except `ctrl+]` and `alt+0`, and a
multi-line paste arrives as one paste, never a submit per line.

| Key | In the panel |
| --- | --- |
| `alt+0` or `ctrl+]` `w` | keys back to the list; the panel stays open |
| `tab` (in the list) | keys back to the panel |
| `` ` `` (in the list) or `ctrl+]` `` ` `` | close the panel |
| click | in the panel it takes the keys, outside it the list does |

The top border names these keys, and draws heavy while the panel has the keys
and light while the list does. Closing the panel never stops the overseer.

- With no overseer running, the panel says so and `enter` starts one in the
  configured mode, exactly as `hv overseer -d` would. Nothing starts until you
  press it.
- While the panel is open the overseer is sized to it. hv lays a session out at
  the smallest size any attached terminal asks for, so another terminal showing
  the overseer at the same time sees it at the panel's size too. Closing the
  panel gives this Console's size back, and the overseer returns to the
  smallest of the remaining terminals (or to the size it was started at, when
  there are none).
- With the panel closed, the Inbox header says `! overseer is waiting on you`
  when it is, or `● overseer has new output` when it printed something since you
  closed the panel.
- The panel needs 40x10. In a smaller window `` ` `` says so and `enter` on the
  overseer's row still opens it full screen; below 64 columns the panel covers
  the whole list. Splitting, the grid and switching agents are refused inside
  the panel: open the overseer full screen for those.

## Starting a day of work: hv up

Opening three repositories, starting an agent in each, splitting one for a
test watcher and dragging the dividers is the same ritual every morning.
`hv up` does it from a file you check in: `hv.json` in the repository, which
names the sessions, the agent or command in each pane, and how the panes are
split.

```sh
hv up -init         # write hv.json from what is running now (never overwrites)
hv up -dry-run      # print what would start; starts nothing, not even a daemon
hv up               # start what is not running, then attach to the first session
hv up -d            # the same, without attaching
hv down             # stop what this file started (asks first; -y does not)
```

`hv up` reads `hv.json` in the current folder or the nearest folder above it;
`-f <file>` or `hv up <file>` names another. A full example
([docs/hv.example.json](hv.example.json)):

```json
{
  "$schema": "https://raw.githubusercontent.com/Dukotah/hv/main/docs/hv-up.schema.json",
  "sessions": [
    {
      "name": "api",
      "prompt": "Read TODO.md and start on the first item.",
      "layout": {
        "split": "columns",
        "ratio": 0.6,
        "panes": [
          { "name": "main", "agent": "claude", "dir": "services/api", "focus": true },
          {
            "split": "rows",
            "panes": [
              { "name": "review", "agent": "codex", "dir": "services/api", "worktree": "review" },
              { "name": "tests", "command": ["go", "test", "-count=1", "./..."], "dir": "services/api" }
            ]
          }
        ]
      }
    },
    {
      "name": "web",
      "layout": { "agent": "claude", "dir": "web" }
    },
    {
      "name": "docs",
      "layout": {
        "split": "columns",
        "panes": [
          { "agent": "gemini", "dir": "docs" },
          { "agent": "claude", "dir": "docs" },
          { "command": ["sh"], "dir": "docs" }
        ]
      }
    }
  ]
}
```

| Field | Where | Meaning |
| --- | --- | --- |
| `sessions` | file | the sessions, each started as one hv session |
| `name` | session | required and unique in the file; what `hv attach` and `hv up` know it by |
| `prompt` | session | typed into the session's first pane once its agent is ready, through the same queue as `hv send -queue`, so `hv up` does not wait for it. A folder-trust dialog still needs you first |
| `layout` | session | one pane, or a split |
| `split` | split | `"columns"` (side by side) or `"rows"` (one above the other) |
| `panes` | split | two or more panes or splits; more than two share the space evenly |
| `ratio` | split | the first pane's share of a split of exactly two, `0.1` to `0.9`; default even |
| `agent` | pane | an agent `hv config` lists (`claude`, `codex`, `gemini`, ...), started with your configured command for it |
| `command` | pane | a command line to run instead, such as a test watcher. Neither `agent` nor `command`: the configured default agent |
| `dir` | pane | the folder, relative to the file's folder; default `.` |
| `worktree` | pane | start in the hv worktree of that name of `dir`'s repository, on branch `hv/<name>`: made the first time, reused after (see [worktrees](#several-agents-in-one-repository-worktrees)) |
| `focus` | pane | give this pane the focus; default the first pane |
| `name` | pane | a label for the pane in `hv up`'s output |

**Why JSON.** hv reads it with Go's standard library, as it does its config
file, so `hv up` adds no dependency; and editors that understand `"$schema"`
complete and check the file against
[docs/hv-up.schema.json](hv-up.schema.json). TOML would be nicer to write by
hand but needs a library; YAML needs a bigger one.

**Checked before anything starts.** Every problem in the file is reported at
once, each with its line, column and place in the document, and nothing
starts until there are none:

```
hv: hv.json:16:89: sessions[0].layout.panes[1].panes[1].dir: /home/me/src/services/ap does not exist (it is relative to /home/me/src)
hv: hv.json:24:28: sessions[1].layout.agent: config: no agent called "cluade" (known: claude, codex, gemini, opencode, aider, cursor, copilot, amp, goose, qwen)
hv: nothing was started
```

Unknown fields, a misspelled `split`, two focused panes, a `ratio` on a
three-way split and a worktree pane outside git are refused the same way.

`hv up -dry-run` on the example prints the plan, and starts nothing:

```
hv.json (dry run: nothing is started):
  api                  would start 3 pane(s)
    2 panes side by side, first takes 60%:
      main: claude in services/api: claude  [focus]
      2 panes one above the other, evenly:
        review: codex in services/api (worktree review): codex
        tests: go in services/api: go test -count=1 ./...
    then type its first prompt (41 bytes) when the agent is ready
  web                  would start 1 pane(s)
    claude in web: claude
  docs                 would start 3 pane(s)
    3 panes side by side, evenly:
      gemini in docs: gemini
      claude in docs: claude
      sh in docs: sh
```

**Running it again starts only what is missing.** For each session:

- a session of that name that this file started is left alone (`already running`);
- a session of that name that somebody else started is left alone, and `hv down`
  will not touch it either;
- a session that would start an agent in a folder where the same agent already
  runs, in a session of another name, is not started: a second copy of an
  agent in one folder is never what "bring my agents up" means. Panes in a
  worktree and plain commands are exempt.

**What a file started.** `hv up` labels each session it starts with the file's
absolute path (`up:/home/me/src/hv.json`). The daemon keeps that label with
the session, `hv upgrade` carries it, and the restore list records it, so after
`hv restart` or `hv restore` the session is still the file's. `hv down` stops
the sessions with its file's label and nothing else: never one you started by
hand, whatever it is called. It lists them and asks before stopping them;
`-y` skips the question, and without a terminal it refuses rather than guess.
A worktree is kept, as with `hv kill`. There is no other record of ownership:
hv keeps no state of its own beyond the restore list. A daemon older than this
release does not keep the label; `hv up` says so, and `hv restart` fixes it.

The overseer has no tool that runs `hv down`, and its `stop_agent` refuses
any session it did not start itself, so it cannot stop what a file started.

`hv up -init` writes a starter `hv.json` from the sessions running now: their
panes, splits, ratios and focus, as `hv restore` records them, with folders
relative to the file. An agent is written by name, not by the command line it
runs, because a restored agent runs a resume command a checked-in file should
not repeat; a pane in an hv worktree is written as its repository and the
worktree's name. With nothing running it writes a one-agent template. Sessions
`-init` wrote down were not started by the file, so `hv up` reports them as
somebody else's until they are stopped and started with `hv up`.

## Several agents in one repository: worktrees

Two agents in one checkout edit the same files and trample each other.
`hv new -worktree` gives each its own [git worktree](https://git-scm.com/docs/git-worktree):
a separate directory on a new branch, sharing the repository's history.

```sh
cd ~/src/api
hv new -d -worktree pagination      # branch hv/pagination in .hv/worktrees/pagination
hv new -d -worktree                 # a name hv picks: hv/claude, then hv/claude-2, ...
hv worktree ls
```

- **Where.** `<repo>/.hv/worktrees/<name>`, from the repository's main checkout
  even when you run it inside another worktree. Inside the repository rather than
  beside it, so no new folder appears among your projects (where hv's own project
  picker would offer it as one more repository), and the place is found from the
  repository alone. The main checkout does not show it as untracked: hv adds
  `/.hv/worktrees/` to `.git/info/exclude`, git's per-clone ignore file. It never
  edits your `.gitignore`. To put them elsewhere set `"worktree_dir"` in
  `config.json`: a relative path is inside each repository; an absolute one holds
  a folder per repository (`<dir>/<repo>/<name>`), and then nothing is excluded.
- **Names.** The branch is `hv/<name>` and the session is called `<name>`. A
  branch or directory that already exists is refused, not reused, unless you
  add `-reuse`. A name hv picks itself is made unique instead.
- **Where they show.** The Inbox row (`api (hv/api)`, when it fits) and the
  detail pane, `hv status` (a BRANCH column, and a `worktree:` line for one
  agent) and the `worktree` object in `hv status -json`, `hv -json` and the MCP
  tools.
- **Cleanup.** `hv kill` never removes a worktree: the work in it may not be
  committed. `hv worktree rm <name>` does, and deletes the branch when no commit
  on it would be lost. It refuses while an agent is working there, and refuses
  on uncommitted changes, or commits that no other branch or remote branch has,
  unless `-force` — which discards uncommitted changes but keeps a branch that
  holds such commits.
- **Only hv's.** A worktree hv made carries a marker file, `hv-worktree.json`, in
  its own directory inside `.git/worktrees/`. git deletes it with the worktree,
  so hv keeps no state of its own for it. A worktree without the marker is never
  listed, used or removed.
- **Restore.** The roster records each agent's directory, which is its worktree,
  so `hv restore` and `hv restart` bring it back there. A worktree removed in
  the meantime is reported as gone and skipped.
- **The overseer** can start agents in worktrees (`start_agent` with `worktree`)
  and remove only the worktrees it made itself; removing one counts as serious,
  like stopping an agent, so in `semi` it asks you first.

Scripting and agent orchestration — `hv status`, `hv peek`, `hv send` (including `-queue`, which holds a message until the agent is at rest, and `-option`, which answers a menu such as the folder-trust dialog by label), `hv queue`, `hv wait` and the `hv mcp` server — are documented in [AGENT-API.md](AGENT-API.md).

If a pane write stalls for 10 seconds, `hv send` reports `pane_write_timeout` and exits non-zero. Input may still arrive. Check the pane before sending again; hv never retries the write.

## Reading the screen

Sessions are grouped into four buckets, in significance order, and a fifth
for the ones you set aside:

- **waiting on you** — blocked on a question, an approval, or a usage limit. The
  only loud thing on the screen: an amber full-width band, a `!` in the gutter, and
  a `N WAITING` badge in the status bar. Whoever has waited longest is first:
  measured from when it started waiting (the hook's own time, or the poll that
  saw it change), not from when the agent started.

How long a session has been in its state survives closing the Console. The
daemon reads the agents it runs every 2 seconds whether a Console is open or
not, and remembers (in memory only) when each one entered its state; a Console
opened later starts from that, so an agent that has waited 10 minutes still
says so and `w` still jumps to the one that has waited longest. This covers every
agent pane in a session hv started, including splits. An agent hv did not
start and any agent after the daemon itself restarts are dated from when the
Console (or the restarted daemon) first sees them, unless a hook reported
when the state began.
- **finished** — done or idle, ready for a new task (`✓`). Its heading on screen
  reads `READY FOR YOU`, because an agent nobody has asked anything is in it too.
- **working** — leave them alone. Deliberately faint and unmarked.
- **unknown** — state could not be read.
- **set aside** — agents you acknowledged or snoozed (below). Last, dim, and
  not counted in `N WAITING`.

The colour is not the signal on its own: on a 16-colour terminal, under `NO_COLOR`,
or in a grayscale screenshot the band, the `!` and the badge still carry it.

Selection is pinned to a session ID, not to a row number, so the list re-ranking
under your hand never moves what `enter` is pointing at.

### Setting an agent aside

An agent waiting on you stays at the top until it is answered. When you have
seen it and want it out of the way for now, set it aside:

- `m` (or `hv ack <agent>`): until its state changes.
- `z` / `Z` (or `hv snooze <agent> [duration]`, default `1h`): for 15 minutes
  / an hour, or until its state changes, whichever is first.

The row is never hidden. It moves to the `SET ASIDE` section at the bottom, its
reason starts with `seen` or `snoozed 12m` (time left), and it is left out of
the `N WAITING` badge, the tab strip's count, `w`/`alt+w`, and notifications.
`p` still answers it. The same key on a set-aside row puts it back; so does
`hv unsnooze <agent>` (`-all` for every one). `hv snooze` with no agent lists
what is set aside.

"Its state changes" means any other state than the one it was set aside in. A
waiting agent you acknowledged that then works and asks something new comes
back to the top, even if no poll saw it working, when hv knows when each wait
began (a hook, or the daemon for its own panes). A screen that could not be
read for a moment does not end it. When a snooze runs out with the agent still
waiting, you are notified as if it had just started waiting.

The marks are kept in a small file in the cache directory
(`<cache>/hv/aside.json`, `aside-<instance>.json` under `HV_INSTANCE`), so the
Console, the commands and the daemon's notifier all see the same ones. It is
cache, not state: deleting it brings every agent back, and each mark ends on
its own, after a week at most. A mark is keyed on the session's id, and a
process-keyed id carries the process start time, so a new process that reuses
a pid never inherits one; an agent whose start time cannot be read cannot be
set aside.

## Keys — the Inbox

| Key | Action |
| --- | --- |
| `j` / `↓` / `ctrl+n` | move down |
| `k` / `↑` / `ctrl+p` | move up |
| `1-9` | jump to that row |
| `enter` | open the agent |
| `p` then `1-9` | answer a waiting agent's menu with that option |
| `w` / `alt+w` | the agent waiting on you longest |
| `m` | seen: set aside until it changes, or put back |
| `z` | snooze 15 minutes, or put back |
| `Z` | snooze an hour, or put back |
| `n` | new agent here (pane, else background) |
| `o` | pick a project, open its agent |
| `a` / `alt+g` | all agents on one screen |
| `` ` `` | overseer panel beside the list: open/close |
| `tab` | keys to the open overseer panel |
| `,` | settings (prompts, mouse, banner) |
| `s` | stop a background agent |
| `r` | restart an agent that exited |
| `R` | restore agents from last time (if any) |
| `X` | forget agents from last time (if any) |
| `/` | filter by name or folder |
| `esc` | clear the filter |
| `g` | group by state on/off |
| `home` | first row |
| `end` | last row |
| `ctrl+r` | look for agents again |
| `?` | this help |
| `q` / `ctrl+c` | quit |

With the cursor on an agent that is waiting on you in a pane hv runs, the
detail pane lists the options hv read off its menu. `p` and then an option's
number types that answer, the key the agent's harness manifest names for it,
without opening the agent. hv types nothing, and the status line says why,
when it read no options it can type, when the number is not one the menu
offers, when the agent is not in an hv pane, or when the menu changed since it
was read. An answer is sent once and never retried.

`?` inside the app is generated from the keymap itself. This table is a mirror of
it, and `TestDocsKeyTableMatchesTheKeymap` in `internal/ui` fails if the two
ever disagree — so change `bindings` in `internal/ui/keys.go` and this table in
the same commit.

## Getting around

On a tab, `✓` marks completed work or a clean process exit, `✗` marks a failed exit, and `?` marks an exit whose status is unknown.

You do not need the prefix key to move between agents, and these work the same
in the agent list as inside an agent.

| Do this | To |
| --- | --- |
| click a tab on the bottom row | open that agent |
| click `≡ agents` | go back to the agent list |
| click `+` | pick a project and start an agent in it |
| `alt+1` … `alt+9` | open the agent with that tab number |
| `alt+0` | the agent list |
| `alt+w` | the next agent waiting on you (the tab row says how many are) |
| `ctrl+pgdown` / `ctrl+pgup` | next / previous agent |
| `alt+g`, or click `▦ grid` | the grid on / off |
| click a pane | focus it (when a session is split) |
| mouse wheel | scroll the agent's history |

In the agent list: arrows move, `enter` or `→` opens, and the mouse works — click
a row to select it, click it again to open it. The same goes for the project
picker and the settings screen.

### The grid: every agent at once

`a` in the agent list, `alt+g` inside an agent, or a click on `▦ grid` tiles the
screen with one live tile per agent. One tile has the keyboard — the one with
the heavy border — and everything you type goes to that agent.

| Do this | To |
| --- | --- |
| click a tile | give it the keyboard |
| `alt+1` … `alt+9` | give that agent's tile the keyboard |
| `ctrl+pgdown` / `ctrl+pgup` | next / previous tile |
| `ctrl+]` then an arrow | the tile in that direction |
| `alt+g`, or `ctrl+]` then `z` | this agent on its own, full screen |
| `alt+0` | the agent list |

Each tile's border carries the agent's tab number, name and state, so `2 api ✓
ready` in the grid is tab 2. Agents are resized to fit their tile, the same as
in a split, and grow back when you open one on its own. A tile is never drawn
smaller than 34 by 8 cells: on a small window the grid shows as many agents as
fit and says how many it left out; `alt+number` brings any of them in.

To put two agents from the SAME project side by side, split instead: `ctrl+]`
then `|` (side by side) or `-` (stacked) starts a second agent next to the first.

`,` in the agent list opens settings. **Skip permission prompts** starts new
Claude agents with `--dangerously-skip-permissions`, so they keep working
without stopping to ask; it is off until you turn it on, and it means what it
says. **Mouse** and **Banner** can be turned off there too. While the mouse is
on, selecting text with the terminal itself needs `shift` held. **Desktop
notifications**, **Terminal bell** and **Notify when an agent finishes** are
the `notify` keys ([Notifications](#notifications)).

## Keys — a pane

**In a pane, every key belongs to the agent.** `hv` claims exactly one:

| Key | Action |
| --- | --- |
| `ctrl+]` | hv's keyboard: enter command mode (press it again to send a literal `ctrl+]` to the agent) |

That is the whole tax. `ctrl+c`, `esc`, `q`, arrows, function keys, mouse reports
and bracketed pastes all reach the agent untouched, because an agent TUI that
cannot see `ctrl+c` is worse than no multiplexer at all.

Open the pane's `?` help to check for shortcut conflicts. If hv would
intercept a key the focused agent needs, the first rows name the key and
the action it overrides. This check covers Claude Code and Gemini CLI.
Other agents have no reserved list yet. The default prefix conflicts with
neither list.

Everything else is one keystroke behind the prefix. Command mode lasts for one
key, except where a row says it repeats.

| Key | Action |
| --- | --- |
| `?` | this help |
| `\|` / `%` | split right |
| `-` / `"` | split down |
| `x` | close the focused pane |
| `r` | restart an agent that exited |
| `z` | zoom this pane on/off |
| `h` / `←` | focus left |
| `j` / `↓` | focus down |
| `k` / `↑` | focus up |
| `l` / `→` | focus right |
| `o` / `tab` | focus the next pane |
| `1-9` | focus that pane |
| `ctrl+←` | resize left (repeats) |
| `ctrl+↓` | resize down (repeats) |
| `ctrl+↑` | resize up (repeats) |
| `ctrl+→` | resize right (repeats) |
| `n` | next agent |
| `p` | previous agent |
| `t` | workspaces (switch, new, move) |
| `w` | the agent list |
| `g` | all agents on one screen, on/off |
| `d` | same as w: the agent keeps running |
| `[` | scroll back through history, copy |
| `]` | how to paste: use your terminal's own paste key (it arrives as one bracketed paste) |
| `esc` / `q` | back to the pane |

The zoom key follows the active workspace. If another client zooms a pane,
press the prefix and `z` once to restore the split. Older daemons only
report zoom changes made by your own client.

To resize a split, drag the border between two panes with the mouse, or use
the prefix and `ctrl+arrow`, which moves the focused pane's divider that way
(two columns or one row a press). While you drag, only the screen changes; the
agents are resized once, when you let go. Both need a daemon from v0.2.0 or
later, because older ones do not send the layout or accept a new ratio; the
status line says so instead of doing nothing.

Press the prefix and `t` to open the workspace picker for the active session:
`1-9` or `enter` switches workspaces, `[` and `]` step to the previous or next
workspace, `n` creates a new workspace, `r` renames one, `m` moves the focused
pane to another workspace, `x` closes an empty workspace, and `esc` or `q`
returns to the pane. Panes in inactive workspaces keep running and keep their
size; switching back paints their current screen and restores that workspace's
focus. Hidden panes still count in `hv ls`, protect their worktrees from
removal and stay on the list for `hv restore`. Restarting an exited agent with
`r` replaces its pane in its own workspace, even if that workspace is hidden.
Switching workspaces exits scrollback, including when another client switches
the workspace. Closing a non-empty workspace is refused so running panes
are never hidden or lost.
After closing a pane, hv checks all workspaces for remaining panes before
ending the session.

Workspaces require a daemon that advertises the `workspaces`
feature; against an older daemon, no workspace verb is sent and the status line
explains why.

Copy mode stays put between keys, because scrolling is repetitive:

| Key | Action |
| --- | --- |
| `k` / `↑` | up a line |
| `j` / `↓` | down a line |
| `pgup` / `ctrl+b` | up a page |
| `pgdown` / `ctrl+f` | down a page |
| `g` / `home` | oldest line |
| `G` / `end` | newest line |
| `/` | search towards the newest line |
| `?` | search towards the oldest line |
| `n` | next match, the way the search went |
| `N` | previous match |
| `space` / `v` | start selecting |
| `y` / `enter` | copy the selection and leave |
| `esc` / `q` | back to the pane |

Copy mode shows a frozen copy of the pane's history, so the text does not move
under the cursor while the agent keeps working. The mouse wheel opens it too.
An agent that draws on the terminal's alternate screen (Claude Code does)
leaves no history behind it: copy mode then holds only the screen you see, and
the wheel goes to the agent, which scrolls its own transcript.
`/` and `?` open a search prompt on the status row; enter runs it over the same
frozen copy, history and screen together. The search is literal text, and the
case is smart: no capital letter matches either case, any capital matches
exactly. `ctrl+r` in the prompt switches to a regular expression (Go RE2
syntax), `backspace` on an empty prompt or `esc` closes it, and enter on an
empty prompt repeats the last search. Every match on screen is underlined; the
current one is also bold on amber, sits on the cursor line, and is scrolled
into view. `n` and `N` wrap at either end and the status row says so. A word
the terminal soft-wrapped is found across the wrap when the backend recorded
the wrap, and wide (CJK, emoji) characters count as two columns. An
alternate-screen frame is shown but never searched. Scripts get the same search
from `hv peek <agent> -grep <pattern>` ([AGENT-API.md](AGENT-API.md)), which
does search an alternate-screen frame as it looks now, because that frame is
what `hv peek` prints for an agent such as Claude Code.
`y` puts the selection (or the cursor's line) on the system clipboard. To paste
into an agent, use your terminal's own paste: it arrives as one bracketed paste
and passes the same safety gate.

Both tables mirror `DefaultBindings()` in `internal/input/keymap.go`, which is
also what the in-app `?` is generated from.

## Panes, the daemon and detaching

A pane is a real PTY owned by a daemon, not by your terminal. The daemon listens
on a unix socket (a named pipe on Windows) that only your account can open —
whoever can write to it can type into your agents — and a client attaches to a
session over it.

`hv new` starts a session there, `hv attach` opens a Console on it, and
`hv ls` / `hv kill` manage them. The Console paints a daemon-owned pane through
`internal/remote`, a client-side `session.Manager`: it keeps its own VT
emulator per pane, seeded from a snapshot and fed the pane's output bytes, so the
renderer in `internal/ui` is the same code whether the grid lives in this
process or behind the socket. One renderer, one set of bugs.

What that buys, and what is actually tested end to end in `internal/e2e`:

- **A pane outlives its clients.** Detach with `ctrl+] d`, kill the terminal, lose
  the SSH connection: the agent keeps working, and the next `hv attach` is handed
  the same grid. Only `hv kill`, closing the pane, or killing the session ends
  it. Verified live, not just in tests: a session created with `hv new -d`,
  attached, its client SIGTERMed mid-frame, and re-attached from a fresh process
  to the same screen.
- **A gap in the stream is a repaint, never a hole.** Each output event carries a
  sequence number. A gap, or the daemon telling a slow client it dropped events,
  marks the client's mirror stale: arriving bytes are discarded while it re-fetches
  a snapshot, because terminal bytes are not idempotent and replaying them would
  duplicate text as readily as dropping them loses it.
- **Several clients, one session.** Attach from two terminals and both see the
  same panes. The session is laid out at the **smallest** attached viewport,
  because anything larger draws off the edge of the smaller window — and when the
  small client leaves, the session grows back.
- **One wedged client cannot freeze your agent.** A client that stops reading its
  socket gets its events dropped and, eventually, gets disconnected. It never
  back-pressures the PTY.
- **Multi-line paste arrives as one prompt.** Paste a stack trace, a diff or three
  lines of instructions into an agent and it lands as one unsubmitted multi-line
  prompt. This is the gate `hv` exists to pass: zellij's Windows port submits each
  pasted line separately (zellij#3865), which makes a multiplexer useless for
  agent work. `hv` has two always-on tests driving a real `claude` to prove it
  does not, and a third proving the same thing through the daemon and socket.
- **Pasted text cannot type for you.** An `ESC[201~` buried in pasted material
  would otherwise end the paste early and let the rest arrive as keystrokes, with
  a newline for Enter. `hv` strips the markers out of the payload rather than
  escaping them, and never wraps a paste itself.

## Recording an agent's pane

When an agent did something surprising overnight, the pane it did it in may be
gone by morning. `hv record` keeps a recording of everything a pane prints, as
an [asciicast v2](https://docs.asciinema.org/manual/asciicast/v2/) file:

```sh
hv record start api              # or: hv record start api -o ~/api-night.cast
hv record ls                     # what is being recorded, and where
hv record stop api               # prints the file
hv replay ~/.cache/hv/recordings/api-s3-p1-20261224T020000.cast -speed 4 -idle-limit 2s
```

**Nothing is recorded unless you ask.** `hv record start` records one agent;
`"record_all": true` in config.json records every pane the daemon starts, one
file each, from the daemon's next start (and the panes it is running then). The
daemon logs each recording it starts and ends.

**A recording holds everything the agent printed, secrets included**: a token
an agent echoed, a `.env` it printed, whatever was on its screen. So a
recording is created readable by your account alone — `0600` in a `0700`
directory on Linux and macOS; on Windows a protected DACL for you and SYSTEM
only, the same as the daemon's control pipe — and hv never overwrites an
existing file. Without `-o` it goes to `recordings` in hv's cache directory
(`~/.cache/hv/recordings`, `%LocalAppData%\hv\recordings`;
`recordings-<name>` under `$HV_INSTANCE`), or to `"record_dir"` or
`$HV_RECORD_DIR`. Delete recordings you no longer need; hv never does.

**It is the daemon that records**, so a recording goes on with no Console
open, and ends when you stop it, when the agent exits (with a marker giving
the exit code), when the session is killed, or when the file reaches its size
limit. A daemon that stops, or is upgraded in place, closes its recordings with
a marker saying so and does not resume them (with `record_all` the new daemon
starts new files).

**Recording never slows the agent.** The recorder is a subscriber to the pane's
output like any client, under the same rule: it never makes the pane wait. One
goroutine takes output off the pane's stream into a bounded queue (1024 chunks,
8 MiB) and never blocks; another writes the file. When the disk cannot keep up
the queue fills, output is dropped, and the file gets a marker event at that
point — `hv: output was dropped here …` — so a gap is never silent. `hv record
stop` reports how many there were. The file is flushed whenever the queue is
empty, so a crash loses at most what was in flight.

**The file.** A header with the pane's size, the start time, the command and
`env.TERM`, then `"o"` events for output, `"r"` events (`"COLSxROWS"`) when the
pane is resized, and `"m"` marker events for gaps, the exit and the end. It
plays unchanged in `asciinema play`, asciinema's web player and `agg` (which
makes a GIF); `hv replay` is there so you do not need either. `hv replay` plays
only the output: it cannot resize the terminal you run it in, and says so
when that terminal is smaller than the recording. `ctrl+c` stops it.

**Size.** Each file stops at 256 MiB (`"record_max_mb"`), with a marker
saying it reached the limit; the recording then ends. How fast a file grows
depends on the agent (one that redraws its screen constantly writes far more
than one that waits); the limit is there so a runaway agent cannot fill the
disk. Raise it for long, busy sessions.

| Key | Values | Default | What it does |
| --- | --- | --- | --- |
| `record_all` | `true`, `false` | `false` | record every pane the daemon starts. Read when the daemon starts. |
| `record_dir` | a directory | hv's cache directory | where recordings without `-o` go. |
| `record_max_mb` | a number of MiB | `256` | when a recording stops. |

MCP: `start_recording` and `stop_recording` do the same for an orchestrating
agent (docs/AGENT-API.md). Under `hv overseer`, starting a recording needs your
OK except in `auto` mode.

## How hooks give real agent state

Without hooks, a session's state is inferred — the process table and `claude
agents --json --all` can say "busy", not "waiting for you". `hv hooks install`
adds entries to `~/.claude/settings.json` that call `hv agent-hook` on the events
that carry the three transitions the Inbox rests on:

- `UserPromptSubmit` → working
- `Stop` → idle / finished
- `Notification`, `PermissionRequest`, `Elicitation` → **needs input**
- `SessionStart` / `SessionEnd` → lifecycle, so stale state files get pruned

`PreToolUse`/`PostToolUse` are deliberately **not** installed: they fire hundreds
of times a turn and all they would say is "working".

Each event writes a small state file under `$HV_HOOK_STATE_DIR` (default
`~/.cache/hv/agents`), which `hv` reads last in the merge, so hook-reported state
beats inferred state. Every event gets a file of its own
(`<session>.<time>.<nonce>.state`) and the newest one per session is its state,
so two hooks firing at once never fight over one file — which Windows used to
refuse. The next event prunes the older files; the single `<session>.json` an
older `hv` wrote is still read until something newer replaces it. The hook always exits `0` and prints nothing: a non-zero
hook exit can block the user's tool call, and `hv`'s bookkeeping must never fail
somebody's agent.

Install is idempotent and uninstall is exact. Every entry `hv` writes carries a
version marker in its argv, and `uninstall` removes entries carrying that marker
and nothing else, so a third-party hook on the same event survives. The first
rewrite of a settings file leaves a `.hv.bak` beside it, and later ones never
overwrite that backup. `hv hooks diff` shows you the change as a unified diff first.
A settings file that starts with a UTF-8 byte-order mark keeps it.
Restart a Claude Code session for new hooks to take effect.

## Keep-awake

An agent run that outlives your attention is worthless if the machine suspends
halfway through. `hv keep-awake` holds sleep off:

| Mode | Behaviour |
| --- | --- |
| `off` | never hold. The default: a multiplexer that pins a laptop awake forever is a bug. |
| `on` | hold for as long as `hv` runs. |
| `agents` | hold only while an agent is actually working. |

After a successful `hv keep-awake on`, leave the command running and press
Ctrl+C to release the hold. In a second terminal, run `hv status` without names to see the keep-awake line below the fleet.
`hv keep-awake` writes its PID and status to a cache file while running and
removes it on exit. The status command reads that file and prints `keep-awake: off`
when no file exists or its PID is no longer running. `NOT held` warns that a
requested hold has been lost. Reading status never requests a hold or edits
the file.

The mechanism is per platform: `SetThreadExecutionState` on Windows,
`systemd-inhibit` on Linux, `caffeinate` on macOS.

**Under WSL this needs the Windows helper.** A Linux-side inhibitor cannot reach
Windows power management at all, so on a Modern Standby machine the host suspends
while `hv` is cheerfully holding a Linux lock. `hv` refuses to pretend: with no
helper configured it reports **degraded**, prints the limitation and the fix, and
exits **3**.

```sh
GOOS=windows GOARCH=amd64 go build -o /mnt/c/Users/<you>/bin/hv-awake.exe ./cmd/hv-awake
export HV_AWAKE_HELPER=/mnt/c/Users/<you>/bin/hv-awake.exe
hv keep-awake agents      # exit 0, and the hold is real
```

`-allow-linux-under-wsl` takes the Linux-side hold anyway. It is honest about
being useless against Windows sleep; use it only on a Linux host that `hv`
mis-detects as WSL.

## What works today, and what does not

Works:

- **Discovery**: background sessions (`claude agents --json --all`), interactive
  ones (the process table plus `tuios.dev/harness`), and hook state, merged so one
  session is never listed twice and the best state wins. A process title such
  as `npm install @openai/codex` does not create an Inbox entry.
- **The Inbox**: the ranking, the buckets, and the `N WAITING` badge.
- **Native Windows**: the daemon listens on a named pipe, panes are ConPTY, and
  process discovery reads the Windows process table. Typing, pasting, resizing,
  scrollback and the project picker are exercised against a real console there.
- **One home for every agent**: plain `hv` is a client of the daemon, so `n`, the
  project picker and `hv new` all make the same kind of session, and `enter` on
  any of them opens it.
- **Scrollback and copy mode**, and history that survives the pane being resized.
- **The grid**: every agent tiled on one screen, each one live and typeable.
- **Bringing agents back**: after a reboot, a crash or a forced daemon restart,
  the Console says which agents were running and `R` (or `hv restore`) starts
  them again in the same folders, continuing each Claude conversation. hv
  records which conversation each Claude agent is in, from Claude Code's own
  `~/.claude/sessions/<pid>.json` (used only when its start time matches the
  live process) or, where hv's hooks are installed (`hv hooks`), from their
  reports, and resumes that one by id (`claude --resume <id>`), so two agents
  in one folder come back as their own conversations; it also waits for the
  old agent process to be gone first, so Claude does not reopen the
  conversation as a copy. Where it does not know (macOS, where hv cannot read
  process start times; a Claude Code that writes no pid file; agents other
  than Claude), it continues the folder's most recent conversation
  (`--continue`), but for at most one agent per folder: another agent in the
  same folder with an unknown conversation, or one whose `--continue` would
  reopen a conversation another agent resumes by id, starts fresh, and
  restore says so for that pane with the reason. A fresh start counts as
  back, not as a failure.
  If Claude lists the conversation as running in the background, restore
  shows `claude attach <job-id>` instead of starting a second copy. For
  `--continue`, hv checks the most recently modified saved transcript. If
  the listing is unavailable or the newest files tie, restore proceeds as before.
  If Claude then refuses to continue because the conversation is running in
  the background, the pane status points you to `claude agents` and shows
  how to close the exited pane (`ctrl+]` then `x`).
  Each session comes back at the size it had, not the restoring terminal's,
  and a split session with all its panes in the layout it had: the same
  splits, divider ratios, focus and zoom, each Claude pane resuming its own
  conversation where hv knows it (above), and otherwise one continuing the
  folder's latest and the others starting fresh, each named with the reason
  (`alpha: 1 of 2 panes back, 1 started fresh`). A pane whose folder is gone,
  whose agent will not start, or
  whose conversation is running in the background is named with the reason,
  and the rest of the session comes back around it.
- `enter` on a **background** session suspends the console and hands the terminal
  to `claude attach`; on an **interactive** session inside tmux it jumps to that
  pane.
- `n` / `s` / `r` on background sessions, and a log tail in the detail pane.
- **The multiplexer engine**: PTY panes with a real emulator, the BSP layout with
  exact tiling, snapshots and reattach, the modal keymap with full passthrough,
  the daemon and its protocol, and the session manager that ties them together.
  All of it is proven end to end against a real `claude` in
  `internal/e2e`, including the paste gate, surviving a client that drops
  dead, surviving the daemon server shutting down under a live pane, and a
  subscriber that never reads stalling neither the pane nor anybody else.
- **Falling behind is bounded and honest**: a client that cannot keep up has its
  events DROPPED rather than the pane's output stalled behind its socket, and is
  sent `resync` so it repaints from a snapshot. A wedged client is one repaint,
  not a frozen agent.
- **Geometry changes are pushed**: `layout` tells an attached client its panes
  moved (it carries no geometry; the client repaints from the session's state).
- **Reloading the daemon without stopping work**: `hv upgrade` replaces the
  daemon's process image with `syscall.Exec`, which keeps the pid, the child
  processes and the PTY descriptors, and the new image adopts the panes from a
  versioned handoff (layout + grids + descriptor numbers). Proven live: pid
  unchanged, the agent's own process unchanged, its grid intact, twice in a row.
  An inherited child is reaped with `wait4` rather than `os/exec`, and a child
  the previous image already reaped reports "status unknown" instead of
  inventing a success. Attached consoles are dropped and reattach; that trade is
  deliberate, because a client is cheap and a pane is not.
- **The same on native Windows, by a different road**: Windows has no exec, so
  `hv upgrade` starts a new daemon process, duplicates each pane's ConPTY
  handles into it (the pseudoconsole's signal pipe, which is what keeps conhost
  and the agent alive, plus its data pipes, its conhost and the agent's process
  handle) and hands it the same versioned handoff over a pipe. It is two-phase:
  the old daemon fences its panes, the new one adopts every pane with its
  output held and says so, and only then does the old one let go and exit. Any
  failure before that point — the new daemon not starting, refusing, dying or
  going quiet — leaves the old daemon serving every pane. The daemon pid
  changes, the agent's does not; `hv upgrade` reports both and checks the new
  daemon serves every session it was handed. Proven live on Windows 11 and on
  `windows-latest`: same agent process, screen intact, input and resize work
  afterwards, twice in a row ([ADR-002](ADR-002-windows-upgrade.md)).
- **The daemon lifecycle**: `hv new` starts a daemon if none is running
  (detached, own process group, logging to `<cache>/hv/daemon.log`), `hv ls`
  never starts one, `hv kill-daemon` refuses while a session is alive.
- **Degrading gracefully**: a source that fails costs freshness, not the screen —
  the last good list stays up with the error in the status bar.

Does not, yet:

- **Interactive sessions other terminals own still cannot be attached.** `claude
  attach|logs|stop|respawn` work on background sessions only; on an interactive
  one they fail with `No job matching '<name>'`. An interactive session outside
  tmux is something `hv` can show you and nothing more.
- **Answering from the Inbox is numbered menus only.** `p` and a number picks
  an option; approve/deny keys and typed replies still mean opening the agent.
- **No ack/snooze** for notifications, and a turn shorter than the two-second
  look (the Console's or the daemon's) can finish without one.
- **A daemon that is KILLED still takes its panes with it.** `hv upgrade` carries
  them across a deliberate, graceful code reload; a crash, a `kill -9` or a reboot
  does not keep the processes alive. What survives is the roster: `hv restore`
  (or `R` in the Console) starts each agent again in its folder and continues its
  Claude conversation, but whatever it was doing at that moment is lost, and its
  scrollback is not restored.
- **On Windows, a new daemon that dies during the hand-over takes the agents
  with it.** Once the old daemon has let go there is one owner, and if that
  process dies in the moment before it is serving, its agents end, as they
  would with any crashed daemon. They are never orphaned: a pseudoconsole
  whose last holder is gone ends its agent. And the first upgrade onto this
  release is from a daemon that predates the Windows handoff, which refuses
  `hv upgrade`; that one reload has to be `hv restart`.
- **A client's preferences do not all cross the wire.** Layout constraints and a
  per-pane scrollback size have no protocol field, so a remote client gets the
  daemon's defaults for both.
- **Two clients, one session, is tested but lightly used.** The session clamps to
  the smallest attached viewport and grows back when that client leaves (both
  cases have live tests against a real daemon); the ergonomics of actually
  working that way have had no real use.

## Troubleshooting

**Start with `hv doctor`.** It checks the daemon (running, same build as this
`hv`, control channel private, no stale socket), the config file (parses, no
misspelt keys), Claude Code's hooks, which agent CLIs are on `PATH` and their
versions, the cache directory, keep-awake, the terminal, WSL and the keep-awake
helper, notifications, and the list `hv restore` would bring back (with no
daemon running, that includes the agents the last daemon was running). Each line is
`✓` fine, `!` worth a look, or `✗` broken, with the fix under it. It changes
nothing — the fixes are for you to run, and some (`hv restart`) stop agents, so
it says so. `hv doctor -json` is the same for a script or an agent: an `ok`
field and one object per check (`id`, `status` of `ok`/`warn`/`fail`,
`message`, `fix`, `detail`). It respects `HV_INSTANCE`.

**`hv: process/harness discovery unavailable, state will be coarse`** — the
process-table reader could not start (the platform is neither Linux nor Windows). `hv` carries on
with the daemon listing alone; background sessions are complete, interactive ones
are coarse or missing.

**`the hv daemon is from an older build`** — you installed a new `hv` while the
daemon from the previous one was still running, which is normal: the daemon is
what keeps your agents alive. `hv` will not restart it for you, because that
stops them. When you are ready, `hv restart`: it restarts the daemon and starts
every agent again in its folder, continuing each Claude conversation.

**Empty list, "discovery failed"** — usually `claude` is not on your `PATH`; the
console prints the source's own error, which says so. Run
`claude agents --json --all` by hand; if that works and `hv` does not, the scan
timed out (`-timeout`).

**States look stale, or nothing is ever "waiting on you"** — hooks are not
installed or are out of date. `hv hooks status` says which; `hv hooks install`
fixes both, and the sessions already running need restarting to pick it up. Note
that `install` writes to `~/.claude/settings.json` unless you pass `-path`.

**`hv keep-awake` exits 3** — that is the honest answer, not a failure. Under WSL
with no `$HV_AWAKE_HELPER` no hold can stop Windows suspending; build
`cmd/hv-awake` for `GOOS=windows` and point the variable at its `/mnt/c/...`
path.

**`another hv daemon is already listening on this endpoint`** — one daemon per
user, decided by pinging the existing socket rather than by the presence of a
file. If a crash left a socket behind, the next start takes it over
automatically; a daemon that answers the ping is a daemon you should talk to,
not replace.

**A pasted block submitted itself line by line** — that is zellij#3865 and `hv`
may not ship with it. Run
`go test -run TestGate ./internal/pane/` and
`go test -run TestWholeStack ./internal/e2e/`; both drive a real `claude` and
both must be green.

**Tests skip with "the claude binary is not on this machine"** — the end-to-end
proofs need a real `claude` on `PATH`. They also skip under `-short`. A green
`-short` run has not proved the gate.

**A session's name is a wall of text** — `claude --bg "<prompt>"` names the
session after its whole prompt. The list ellipsises it; the detail pane shows the
full name wrapped. Name background sessions yourself to avoid it.

**`stop`/`respawn` says `No job matching`** — the focused session is interactive.
Only background sessions can be controlled.

**`enter` says "nothing to attach to"** — an interactive session outside tmux. Go
to the terminal that owns it; `hv -json` reports its `pid` and `cwd`.

**Terminal too small** — below 34x6 the console shows the waiting count and asks
to be widened. `hv -once` works at any size.

**The screen says `stale 12s`** — polls are failing or slow. `ctrl+r` forces one;
the status bar carries the reason.
