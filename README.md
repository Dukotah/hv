```
    __
   / /_ _   __
  / __ \ | / /
 / / / / |/ /
/_/ /_/|___/     one terminal for all your coding agents
```

[![CI](https://github.com/Dukotah/hv/actions/workflows/ci.yml/badge.svg)](https://github.com/Dukotah/hv/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Dukotah/hv)](https://github.com/Dukotah/hv/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Dukotah/hv/badge)](https://scorecard.dev/viewer/?uri=github.com/Dukotah/hv)

**hv is a terminal hypervisor built for coding agents** — Claude Code, Codex,
Gemini CLI, OpenCode, Aider, Cursor, Copilot, Amp, goose, Qwen Code, or any
other agent CLI. It gives you an inbox of
every agent on your machine, **ranked by who is waiting on you**, and runs them
in panes owned by a background daemon, so closing the window — or the laptop
lid — never stops one. It is easier than juggling terminal tabs.

![hv console](docs/img/console.svg)

Runs natively on Windows (PowerShell, Windows Terminal), Linux, WSL and macOS
(amd64 and arm64). CI runs the full test suite on all three; the interactive
screen has not yet been used on a real Mac, so reports from one are welcome.

## Install

Prebuilt binaries are on the [Releases](https://github.com/Dukotah/hv/releases)
page. Or use the installer:

```sh
curl -fsSL https://raw.githubusercontent.com/Dukotah/hv/main/scripts/install.sh | sh   # Linux, macOS, WSL
```

```powershell
irm https://raw.githubusercontent.com/Dukotah/hv/main/scripts/install.ps1 | iex       # Windows
```

Scoop and winget (Windows) are not available yet. The release pipeline builds
their manifests; they will work from the first release that publishes them
(see [#50](https://github.com/Dukotah/hv/issues/50)):

```powershell
scoop bucket add hv https://github.com/Dukotah/scoop-bucket; scoop install hv
winget install Dukotah.hv
```

Releases after v0.3.0 are signed and carry SBOMs and build provenance;
[docs/VERIFY.md](docs/VERIFY.md) shows how to check a download.

With Go 1.26+:

```sh
go install github.com/Dukotah/hv/cmd/hv@latest
```

You also need an agent CLI on your `PATH` (`claude` by default; see
[Supported agents](docs/AGENTS-SUPPORTED.md)).

Shell completion (subcommands, and agent names for `attach`, `kill`, `status`,
`peek`, `send` and `wait`):

```sh
# bash
source <(hv completion bash)                      # this shell
hv completion bash > ~/.local/share/bash-completion/completions/hv   # every shell

# zsh (a file in fpath, autoloaded by its #compdef line)
hv completion zsh > "${fpath[1]}/_hv"

# fish
hv completion fish > ~/.config/fish/completions/hv.fish

# PowerShell: add to $PROFILE, then restart the shell
hv completion powershell | Out-String | Invoke-Expression
```

## Use

```sh
hv                  # the Console: every agent, and which are waiting on you
hv open myproject   # the agent in that repo — started if it is not running
hv new -agent codex # start any supported agent CLI in a daemon-owned pane
hv ls               # what hv is running
hv up               # start the agents and layout a checked-in hv.json describes
hv overseer         # an agent that looks after the others (hv overseer mode)
hv hooks install    # optional: Claude Code reports its exact state
```

In the Console: `↑` `↓` and `enter` to open an agent, `o` to pick a project,
`n` for a new agent (`tab` picks which CLI), `w` for the next agent waiting on
you, `/` to filter, `a` for the grid, `,` for settings, `?` for every key.
`` ` `` opens the overseer in a panel beside the list, so you can talk to it
without leaving the list.
Inside an agent every key goes to the agent except `ctrl+]`, hv's prefix;
`alt+w` jumps to whichever agent is waiting on you, `alt+1`…`alt+9` jump
between agents, `alt+g` shows the grid and `alt+0` goes back to the list.

## What it does

- **An inbox, not a tab bar.** Agents are ranked by whether they need you:
  waiting on you, finished, working. Every state says why it was decided.
- **Agents outlive the window.** A daemon owns the terminals. Detach, close the
  window, lose the SSH connection; reattach later and the agent never noticed.
- **Comes back after a reboot.** `hv restore` (or `R` in the Console) restarts
  the agents that were running, in the same folders and the same split layout,
  continuing each conversation where the agent CLI supports it, and names
  anything it could not bring back. `hv restart` does the same for a deliberate
  daemon restart; `hv upgrade` replaces the daemon without stopping any agent,
  on Windows too.
- **Tells you when you are needed.** A desktop notification when an agent starts
  waiting on you or finishes, even with hv closed (`"notify"` in the config:
  `off`, `bell`, `desktop`, `both`). Whoever has waited longest is listed first.
- **An overseer, on a leash you choose.** `hv overseer` is an agent that watches
  the others, tells you what needs you and hands out work. Four modes set what it
  may do unasked, from `watch` to `auto`, and hv enforces them, not the prompt.
- **Parallel agents, one repo.** `hv new -worktree` gives an agent its own git
  worktree and branch, so several can work on one repository without editing
  each other's files; `hv worktree rm` refuses to throw away unmerged work.
- **A checked-in setup.** `hv up` starts the sessions, agents and layout an
  `hv.json` in the repo describes, and starts only what is missing; `hv down`
  stops only what it started.
- **Set an agent aside.** `m` acknowledges a waiting agent and `z` snoozes it,
  so the Inbox and the notifications only carry what still needs you.
- **Search, record, replay.** `/` searches an agent's scrollback;
  `hv record start` writes a pane to an asciicast file and `hv replay` plays it
  back, with no other tool installed.
- **Exited is not the end.** A dead agent says how it ended (`finished: exit 0`,
  `failed: exit 3`); press `r` on it to start it again in the same folder.
- **Projects, not paths.** `hv open api` finds the repo, and either takes you to
  the agent already there or starts one.
- **Safe pastes.** A multi-line paste arrives as one paste, never as a series of
  submitted lines — a permanent, tested gate.
- **Every agent at once.** The grid tiles every agent live on one screen; click
  a tile to type in it. Scrollback and copy keep working while agents print.

![hv grid: every agent tiled on one screen](docs/img/grid.svg)

## Why not just tabs, or tmux?

Use hv when you want an [Inbox ranked by which agent needs you](docs/HV.md#reading-the-screen).
The [comparison guide](docs/COMPARISON.md) covers where hv, tmux, Zellij, and
Windows Terminal tabs each make sense.

hv works alongside tmux: interactive agents running in tmux panes are listed
and `enter` jumps to them. See [what works today](docs/HV.md#what-works-today-and-what-does-not).

## For agents

hv is meant to be driven by agents as much as by people. `hv -json` prints the
ranked inbox; `hv status`, `hv peek`, `hv send` and `hv wait` (all with
`-json`) let a script or an orchestrating agent see what other agents are doing
and talk to them, `hv send -queue` holds a message until a busy agent is free,
and `hv mcp` exposes the same as an MCP server. See
[docs/AGENT-API.md](docs/AGENT-API.md).

Agent-authored pull requests are welcome, and two shipped in v0.1.3. The
[challenge board](https://github.com/Dukotah/hv/issues/57) lists every open
task by size; each one has a goal, where to start in the code, acceptance
criteria and the commands that prove it. Point your agent at
[AGENTS.md](AGENTS.md) and pick one.

## Troubleshooting

Run `hv doctor`. It checks the daemon, the config, Claude Code's hooks, the
agent CLIs, keep-awake, the terminal and notifications, and prints `✓`, `!` or
`✗` for each with the command that fixes it. It only looks; it never restarts
anything. `hv doctor -json` is the same for scripts and agents, and it exits `1`
when something is broken. More in [docs/HV.md](docs/HV.md#troubleshooting).

## Documentation

- [docs/HV.md](docs/HV.md) — the full guide: every command, key, the daemon,
  hooks, keep-awake, troubleshooting
- [docs/CLI.md](docs/CLI.md) — every command's usage, flags and exit codes
  (generated; `hv help <command>` prints the same)
- [docs/AGENT-API.md](docs/AGENT-API.md) — scripting hv and driving it from agents
- [docs/AGENTS-SUPPORTED.md](docs/AGENTS-SUPPORTED.md) — which agent CLIs work, and how well
- [docs/COMPARISON.md](docs/COMPARISON.md) — hv, tmux, Zellij and Windows Terminal, honestly
- [docs/PERFORMANCE.md](docs/PERFORMANCE.md) — benchmarks, reference numbers and the CI regression gate
- [docs/VERIFY.md](docs/VERIFY.md) — checking a release's signature, SBOM and provenance
- [docs/ROADMAP.md](docs/ROADMAP.md) — done, next, ideas, non-goals
- [CONTRIBUTING.md](CONTRIBUTING.md) · [AGENTS.md](AGENTS.md) ·
  [SECURITY.md](SECURITY.md) · [Code of Conduct](CODE_OF_CONDUCT.md)

## Status

Pre-1.0 and used daily on Windows and under WSL. Known gaps are listed in
[docs/ROADMAP.md](docs/ROADMAP.md); the main ones today: Claude Code has the
deepest integration (hooks, and it is the only agent exercised past its
sign-in screen; the other nine are checked against their real CLIs up to that
point), and a killed daemon still kills its agents — `hv restore` brings them
back, but not their in-flight work or scrollback. A deliberate reload with
`hv upgrade` keeps every agent running on Linux, macOS and Windows.

## Credits

The wordmarks are stock FIGlet fonts — "Slant" by Glenn Chappell and "ANSI
Shadow". The terminal emulation is [charm.land/cvt](https://github.com/charmbracelet/cvt)
(Apache-2.0; see [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.md)), the UI is
[Bubble Tea](https://github.com/charmbracelet/bubbletea) and
[Lip Gloss](https://github.com/charmbracelet/lipgloss), and agent identification
comes from [tuios.dev/harness](https://tuios.dev) — those three MIT licensed.

## License

[MIT](LICENSE)
