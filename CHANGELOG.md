# Changelog

All notable changes to hv are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and hv uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Before 1.0, a minor
version may change commands, flags or the daemon protocol; the entry says so
when it does.

The GitHub Release for each tag also carries a commit-by-commit list generated
from conventional-commit messages.

## [Unreleased]

## [0.1.0] - 2026-12-08

The first public release.

### Added

- **The Console.** Every Claude Code session on the machine in one list, ranked so
  the agents waiting on you come first, with the reason each one is where it is.
  `hv -once` and `hv -json` print the same list without a terminal, for scripts.
- **Daemon-owned panes.** `hv new`, `hv attach`, `hv ls`, `hv kill`: agents run in
  a background daemon that starts on demand, so closing, crashing or detaching the
  window never stops one. Scrollback, selection and copy, and splits inside a pane.
- **The grid.** Every agent tiled on one screen; click a tile to type in it.
- **Projects.** `hv open [project]` goes to the agent in a project, starting one if
  needed. A config file (`hv config`) sets project roots and the pane command.
- **`hv upgrade`** (Linux, macOS): reload the daemon's code in place without
  restarting the agents running in it.
- **`hv restart`**: the Windows answer to `upgrade`. Restarts the daemon on the
  installed build and brings every agent back with its conversation continued.
- **`hv restore`**: bring back the agents that were running when hv last stopped.
- **`hv hooks install|status|diff|uninstall`**: let Claude Code report its exact
  state to hv, instead of hv inferring it from the screen. Install is idempotent
  and uninstall removes only what hv wrote.
- **`hv keep-awake off|on|agents`**: hold off sleep while agents work. Under WSL
  this needs the Windows-side helper `hv-awake.exe`, which ships in the Windows
  release archives.
- **`hv version`** (`hv --version`, `hv -v`, `hv version -json`): the build's
  version, commit, date, Go version and platform, and whether the running daemon
  is the same build. The daemon now reports this same identity in its handshake,
  so `hv upgrade` names the build it moved to.
- Native Windows support (ConPTY, named-pipe control endpoint), alongside Linux
  and WSL. macOS builds and is vetted in CI; its tests are not yet gating.
- **Any agent CLI.** Claude Code, Codex, Gemini CLI, OpenCode, Aider, Cursor,
  Copilot, Amp, goose and Qwen Code are known by name (`hv new -agent codex`,
  `"agent"` in the config, `tab` in the new-agent box). Each gets its own
  skip-permissions flag and resume arguments; see `docs/AGENTS-SUPPORTED.md`
  for what has been verified against the real CLI.
- **Agent API.** `hv status`, `hv peek`, `hv send` and `hv wait`, all with
  `-json`, so a script or an orchestrating agent can read, answer and wait on
  other agents without a terminal. See `docs/AGENT-API.md`.
- **MCP server.** `hv mcp` exposes the same as tools
  (`claude mcp add hv -- hv mcp`).
- **Jump to waiting.** `w` in the Console or `alt+w` anywhere opens the next
  agent waiting on you; the tab row shows how many are.
- Console fixes from a Windows QA pass: agents started from hv are always
  listed, splits start the configured agent, a clear message when the agent
  CLI is not on PATH, and no dead ends after an agent exits.

### Release engineering

- Prebuilt binaries for Linux, macOS and Windows on amd64 and arm64, built by
  GoReleaser with `CGO_ENABLED=0` and `-trimpath`, with `checksums.txt`.
- One-line installers that verify the download's SHA-256 before installing:
  `scripts/install.sh` (Linux, macOS, WSL) and `scripts/install.ps1` (Windows;
  safe to run while hv is running, and never restarts the daemon).
- CI on Linux, Windows and macOS, plus `go test -race`, golangci-lint for all
  three platforms, govulncheck, and a cross-compile of every release target.
- LICENSE (MIT), CONTRIBUTING, SECURITY and issue templates.

[Unreleased]: https://github.com/Dukotah/hv/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/Dukotah/hv/releases/tag/v0.1.0
