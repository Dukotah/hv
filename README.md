```
    __
   / /_ _   __
  / __ \ | / /
 / / / / |/ /
/_/ /_/|___/     one terminal for all your coding agents
```

`hv` is a terminal multiplexer built for coding agents. It shows every Claude Code
session on your machine with the ones **waiting on you** at the top, and it runs
agents in panes owned by a background daemon — so closing the window, or the
laptop lid, never stops one.

It works in native Windows (PowerShell, Windows Terminal), Linux and WSL. macOS
builds but has not been run yet.

## Install

Needs Go 1.26+ and the `claude` CLI on your `PATH`.

```sh
go install github.com/Dukotah/hv/cmd/hv@latest
```

From a checkout, on Windows: `pwsh scripts\install-hv.ps1` (builds, installs, adds
it to your PATH).

## Use

```sh
hv                  # the Console: every agent, and which are waiting on you
hv open             # list your projects
hv open myproject   # the agent in that repo — started if it is not running
hv ls               # what hv is running
```

In the Console:

| Key | |
| --- | --- |
| `↑` `↓`, `enter` | move, open an agent |
| `o` | pick a project and get an agent in it |
| `n` | new agent here |
| `/` | filter |
| `a` | all your agents on one screen (the grid) |
| `,` | settings (skip permission prompts, mouse, banner) |
| `?` | every key |

Inside an agent, every ordinary key goes to the agent. To get around:

| Do this | To |
| --- | --- |
| click a tab on the bottom row | switch agent |
| `alt+1` … `alt+9`, `alt+0` | jump to an agent, or back to the list |
| `ctrl+pgdown` / `ctrl+pgup` | next / previous agent |
| `alt+g`, or click `▦ grid` | every agent tiled on one screen; click a tile to type in it |
| mouse wheel | scroll the agent's history; `space` selects, `y` copies |
| `ctrl+]` then `\|` or `-` | split: a second agent beside or below |
| `ctrl+]` then `?` | everything else |

## What it does

- **An inbox, not a tab bar.** Agents are ranked by whether they need you:
  waiting on you, finished, working. `hv hooks install` lets Claude Code report
  its exact state.
- **Agents outlive the window.** A daemon owns the terminals. Detach, close the
  window, reattach later; the agent never noticed.
- **Projects, not paths.** `hv open api` finds the repo, and either takes you to
  the agent already there or starts one.
- **Safe pastes.** A multi-line paste arrives as one paste, never as a series of
  submitted lines.
- **Scrollback and copy** that keep working while the agent keeps printing.

The full guide — every command, key, the daemon, hooks, keep-awake and
troubleshooting — is in [`docs/HV.md`](docs/HV.md).

Not only Claude Code: Codex, Gemini CLI, OpenCode, Aider, Cursor, Copilot, Amp, goose and Qwen Code are supported — see [`docs/AGENTS-SUPPORTED.md`](docs/AGENTS-SUPPORTED.md).

## Status

Early. It is used daily by its author on Windows and under WSL. Known gaps: an
agent does not survive the daemon being killed or the machine rebooting, and
`hv upgrade` (reload the daemon without restarting agents) is Unix only.

## Credits

The wordmarks are stock FIGlet fonts — "Slant" by Glenn Chappell and "ANSI
Shadow". The terminal emulation is [charmbracelet/x/vt](https://github.com/charmbracelet/x),
the UI is [Bubble Tea](https://github.com/charmbracelet/bubbletea), and agent
identification comes from [tuios](https://tuios.dev).
