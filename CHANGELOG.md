# Changelog

All notable changes to hv are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and hv uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Before 1.0, a minor
version may change commands, flags or the daemon protocol; the entry says so
when it does.

The GitHub Release for each tag also carries a commit-by-commit list generated
from conventional-commit messages.

## [Unreleased]

### Added

- `hv doctor [-json]`: one command for when something is off. It checks the
  daemon (reachable, same build as this `hv`, control socket or pipe private,
  stale socket), the config file (parses, unknown keys, bad values), Claude
  Code's hooks, the agent CLIs on `PATH` and their versions, the cache
  directory, keep-awake, the terminal, WSL and `hv-awake.exe`, notifications,
  and the restore list, and prints `✓`/`!`/`✗` with a fix for each. Read-only:
  it never starts, stops, restarts or upgrades a daemon and never edits
  settings. Exits `1` when any check fails.
- `hv new -worktree [name]`: start an agent in a git worktree of its own, on a
  new branch `hv/<name>`, so several agents can work on one repository without
  editing each other's files. Worktrees go in `<repo>/.hv/worktrees/<name>`
  (`"worktree_dir"` in config.json moves them), kept out of `git status` through
  `.git/info/exclude`; `.gitignore` is never edited. An existing branch or
  directory is refused unless `-reuse`.
- `hv worktree ls` and `hv worktree rm <name>`. `rm` refuses while an agent works
  in the worktree, and on uncommitted changes or commits no other branch has
  unless `-force`. `hv kill` keeps the worktree. hv only ever touches worktrees
  it made, recognised by a marker git deletes along with the worktree.
- The worktree and its branch show in the Inbox row and detail pane, `hv status`
  (a BRANCH column), and as `worktree` in `hv status -json`, `hv -json` and the
  MCP tools. `hv restore` brings an agent back in its worktree.
- MCP: `start_agent` takes `worktree` (`"auto"`, or a name); new `list_worktrees` and
  `remove_worktree`. The overseer may remove only worktrees it made.

### Changed

- The daemon coalesces change-only events (`pane.state`, `layout`) sent through
  `Server.Broadcast`: within a 50ms window (`daemon.CoalesceWindow`) a run of
  them for one pane (one session, for `layout`) is sent as the first and the
  latest. A lone event and a transition into `needs_input` are sent at once;
  nothing else waits more than the window, and nothing is reordered (#42).

### Fixed

- `Server.Broadcast` no longer writes to each client in turn. A client that had
  stopped reading held every broadcast for up to the write deadline (5s), per
  stuck client. Each connection now has its own bounded queue and writer:
  overflow is dropped and reported with `resync`, and a write that misses its
  deadline drops the client, as pane output already did.

## [0.3.0] - 2026-12-22

An agent that looks after the others. No protocol changes; the daemon must be
from this version for the overseer to hear about events (`hv restart`, which
stops running agents and brings them back).

### Added

- `hv overseer`: an agent that looks after the other agents. It sees every chat
  on the machine, tells you when one finishes or needs you, and hands out the
  work you give it. Its only tools are hv's; it has no shell and no file access.
  It acts only on agents it started: your own sessions it can look at, not touch.
- Four overseer modes, for how much it may do unasked: `watch`, `cautious`,
  `semi` (the default) and `auto`. Switch with `hv overseer mode <mode>` or in
  the Console's settings (`,`), while it runs. hv enforces the mode in code, in
  a hook before each call and again in the MCP server.
- `hv usage [-json]`: the tokens every Claude Code chat on the machine has used,
  including chats in windows hv did not start and their subagents, with what the
  last five minutes cost. The Console shows the same for the selected agent.
- A warning when a chat makes the same tool call six or more times in a row.
- `hv mcp` has a `list_chats` tool, so an agent that manages the others can see
  every chat on the machine and not only the ones in hv panes.

## [0.2.1] - 2026-12-22

Fixes to things hv said that were not so. No protocol changes.

### Changed

- `hv status` reports the process that holds the machine awake. (#61, by
  @Pybsama)
- `hv -once` and `hv -json` name an agent in an hv pane by its hv name, the one
  `hv status` and `hv send` take, instead of Claude's conversation title (#69).

### Fixed

- hv no longer claims a duration it does not know. A Console that had just
  opened called a job that ended days ago "finished 2s ago", and `hv -once`
  called a turn that had just begun "working 47h". Both now say, for example,
  "finished · started 113h ago", and the Console's time column marks a lower
  bound with a plus (`12m+`).
- Declining a permission prompt moves the agent out of "waiting on you" (#67).
  Claude Code fires no hook for it, so hv now lets the agent's own screen,
  back at an empty prompt after the dialog, end that report. Other reports that
  an agent needs input are not released this way.
- A short turn that starts and ends between two polls is notified. (#80, by
  @estmdll)
- Restore does not reopen a Claude conversation that is already running in the
  background. (#79, by @estmdll)
- A pane that has stopped reading its input can no longer block a delivery for
  ever. (#78, by @estmdll)
- An agent that could not continue because its conversation is running in the
  background says how to close its pane. (#82, by @estmdll)

## [0.2.0] - 2026-12-20

The pane view. Splits are drawn as you made them, dividers move with the mouse
or the keys, the screen repaints when an agent prints instead of polling, and a
waiting agent can be answered without opening it.

The daemon protocol gains one verb and two optional fields, all additive: an
older daemon still works with this Console, which then draws splits with the
labelled provisional tiling and says that resizing needs a newer daemon. Run
`hv restart` once to pick up the new daemon.

### Added

- Splits are drawn from the session's real layout tree (#12). The Mux encodes
  its active workspace's tree into the session info and the daemon carries it
  (optional `SessionLayout.tree`); the pane view asks the tree for rectangles
  instead of guessing an arrangement from the pane list. A tree that does not
  name exactly the session's panes is refused rather than drawn.
- Drag the border between two panes to resize a split (#13). The split follows
  the pointer and the agents are resized once, on release. The prefix plus
  `ctrl+arrow`, which used to say "not supported yet", now moves the focused
  pane's divider. New `split.ratio` verb, advertised as a daemon feature so an
  older daemon is never sent it.
- `hv completion powershell|bash|zsh|fish` prints a shell completion script:
  subcommands complete, and agent names complete for `attach`, `kill`,
  `status`, `peek`, `send` and `wait` from `hv ls` (which never starts a
  daemon). Install notes are in README.md and docs/HV.md. (#63, by
  @saurabhbhoir456)
- Answer a waiting agent from the Inbox (#39). With the cursor on an agent
  blocked on a menu in an hv pane, the detail pane lists its options, and `p`
  then the option's number answers it without opening the agent. hv types
  nothing, and says why, when it could not read the options, the option is not
  offered, or the agent is not one hv can type into.
- A restored agent comes back at the size it had (#38). The roster records
  each agent's columns and rows (optional fields; older roster files load),
  and `hv restore`, `hv restart` and `R` start it at that size instead of 80
  columns.
- The zoom flag is carried in the session info (#52, by @Pybsama), so a zoom
  another client made is shown and `z` toggles from what the session says.

### Changed

- The pane view repaints when an agent prints (#14). It subscribes to each
  visible session and asks only the panes that printed for their damage, so an
  idle screen costs no damage reads and new output is drawn without waiting for
  the next 33ms tick. A Manager whose events cannot be had is polled as before.

### Fixed

Found in the release playtest with real Claude Code agents on Windows.

- After a split, a close or a zoom, the Console reports its size again, so the
  agents are resized to fit inside the new borders. Before, an agent kept the
  size it had and its right-most column was drawn under the new border until
  the next attach.
- A menu option whose label wraps no longer ends the menu. At 80 columns Claude
  Code's permission menu wraps option 2, so option 3 ("No") could not be chosen
  with `hv send` or from the Inbox.
- The status line says "zoomed: 1 of N panes" when a split is zoomed.

### Tests

- `internal/platform`: a grandchild process is ended with its tree (#58, by
  @SatriaBagusNurhadianto).

## [0.1.3] - 2026-12-12

The Console tells the truth. Fixes from the v0.1.2 playtest, two of them from
outside contributors, checked in a second playtest with real Claude Code
agents on Windows.

### Fixed

- With hv's hooks installed, a finished Claude Code agent no longer moves from
  "ready for you" to "waiting on you" a minute after its turn ends, and no
  longer notifies for it. Claude Code sends an `idle_prompt` notification
  after every turn, asked or not, and hv read it as a question.
- Restore brings each Claude Code agent back to its own conversation (#31).
  `hv restore`, `hv restart` and `R` used to continue the folder's most recent
  conversation, and could start before the old process had exited: two agents
  in one folder came back as the same conversation, and Claude sometimes said
  the conversation may be open elsewhere. With hooks installed, the roster now
  records each agent's conversation and resumes it with `claude --resume <id>`,
  after waiting up to 10s for the old process to exit. Without hooks, or on
  macOS, restore continues the folder's latest conversation as before. Roster
  files from earlier versions still load.
- Waiting and idle times no longer reset to 0s when the Console is closed and
  reopened (#32). The daemon remembers, in memory, when each agent it runs
  entered its state and sends it with the session list (new optional
  `heldState`/`heldSince` pane fields; older daemons and Consoles still work
  together). This covers the first pane of every session hv started; agents hv
  did not start, split panes, and anything after a daemon restart are timed
  from when they are first seen, unless a hook says otherwise.
- Claude Code's `@` mention menu no longer reads as "working" (#33). Its agent
  rows look like a spinner line to the bundled screen rules, so hv blanks the
  open menu's rows before those rules read the screen. While the menu is open
  Claude Code hides its spinner, so a turn running under it also reads idle;
  the `@` being typed counts as a draft, so nothing is delivered into it.
- A desktop notification that could not be shown is reported instead of
  dropped (#34). The first failure is logged at warning level once, the
  Console's status line and settings screen show it, and `hv config` has a new
  `notifications:` line naming the last failed send. `docs/HV.md` now says that
  a turn shorter than the two-second check may produce no "finished"
  notification.
- The Console's help lists `R` (restore) and `X` (forget). (#35, thanks
  @Numxhaux)
- A tab for an agent that exited with an error shows `✗`, not the `✓` of
  finished work; an exit with no known status shows `?`. (#35)
- `hv config` says when it rejected a broken config file and fell back to the
  defaults, instead of calling the file "in use". (#35)
- The config file is saved through `atomicio`: a random temporary name, synced
  before the rename, so a crash or two saves at once cannot leave a
  half-written file. (#26, thanks @SatriaBagusNurhadianto)

## [0.1.2] - 2026-12-10

Fixes from a playtest with real Claude Code agents on Windows.

### Fixed

- `hv send` and the MCP `send_to_agent` tool no longer refuse every idle
  Claude Code agent: the faint suggested prompt Claude shows in its box was
  read as an unsent draft.
- `hv send -force <agent> 1` (and MCP `force`) answers the agent's menu by
  pressing that option, instead of typing "1" into the queue as the next
  prompt. An option the menu does not offer is refused with nothing typed.
- One notification per event: `hv attach` and `hv new` now tell the daemon a
  Console is notifying, so the daemon no longer toasts the same agent too.
- Restoring agents (`R`, `hv restore`, `hv restart`) no longer puts up a
  "finished" notification for each one; only an agent seen working can finish.
- The agent list, detail pane and the Console's notifications call an agent
  hv runs by its hv name (the one its tab and `hv ls` use), not Claude Code's
  conversation title, and no longer cut it short to fit " · claude".
- `w` in the agent list opens the agent that has waited longest, not the one
  after the cursor.

## [0.1.1] - 2026-12-09

### Added

- **Notifications.** hv tells you when an agent starts waiting on you or
  finishes: a toast on Windows and WSL, `notify-send` on Linux, Notification
  Center on macOS — even with hv closed, for the agents hv runs. At most one per
  agent every two minutes, never for the agent in front of you. `"notify"` in
  the config (`off`, `bell`, `desktop`, `both`; default `desktop`),
  `"notify_finished"`, or `HV_NOTIFY`. (#9)
- **Waiting longest first.** Each group is ordered by time in state; `hv -json`
  and `hv status -json` gain `lastChange` and `sinceSeconds`. (#10)
- **How an agent ended.** `finished: exit 0`, `failed: exit 3` or
  `failed: signal: killed` in `hv ls`, `hv status`, `hv wait`, MCP and the
  Console; `exitReason` is a new JSON field. (#11)
- **Restart in place.** `r` on an exited agent (in the list or inside its pane)
  starts it again in the same folder and tab, continuing the conversation where
  the agent CLI supports it. (#18)
- **macOS.** hv finds agents it did not start on macOS (sysctl, no cgo), and
  the macOS test suite now gates CI and releases.
- **Agent CLIs checked against the real thing.** All nine non-Claude CLIs were
  installed and their flags checked against their own `--help`; the support
  matrix now says how far each cell is known (verified, help-verified, from
  docs). OpenCode now gets `--auto` with `skip_permissions`, and Amp continues
  its last thread on restore. Past a login screen they are still unproven. (#4)
- `hv attach` with no name and several agents opens the Console to pick one;
  scripts still get the list.
- An empty Console tells a first-time user what to press and which agent CLIs
  it found.

### Changed

- Pane borders show `name · agent` instead of an interpreter path, and plain
  words replace "PASSTHROUGH" and "Inbox" on screen. `?` lists every key. (#19)
- Agents hv runs are listed in tab order.
- Agents found by process get ids that include the start time
  (`pid:<n>@<t>`), so a reused pid never takes over an old identity. (#17)
- The terminal emulator is now `charm.land/cvt` 1.0.0, the successor to
  `charmbracelet/x/vt`: fixes double underline, screen clears keeping the
  background colour, and wide characters wrapping at the right edge. cvt is
  Apache-2.0; its notice ships in `THIRD_PARTY_NOTICES.md`.
- `internal/atomicio` and `internal/platform` were rewritten from scratch.

### Fixed

- **Security (Windows):** the folder holding messages queued for an agent
  inherited its parent's permissions, so Administrators could read it. It now
  grants access only to the current user and SYSTEM, including folders made by
  0.1.0. (#16)
- `hv status` and `hv peek` now identify amp, goose and qwen panes, and the
  first screens of Gemini, Qwen, Aider, Codex and Cursor (trust, sign-in,
  provider choice) read as waiting on you instead of unknown. (#5)
- Concurrent hook updates on Windows no longer lose writes: one state file per
  write, newest wins; the old layout is still read. (#15)
- A control-socket path longer than the OS limit fails with an error naming the
  cause and the fix instead of `bind: invalid argument`.
- The split-resize keys say resizing is not supported yet instead of silently
  doing nothing.

### Tests and CI

- The agent-API and MCP end-to-end tests run on Windows. (#7)
- A smoke step starts the built binary on Linux, macOS and Windows.
- The dead code the lint config excluded by name is gone. (#20)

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

[Unreleased]: https://github.com/Dukotah/hv/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/Dukotah/hv/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/Dukotah/hv/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/Dukotah/hv/compare/v0.1.3...v0.2.0
[0.1.3]: https://github.com/Dukotah/hv/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/Dukotah/hv/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/Dukotah/hv/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/Dukotah/hv/releases/tag/v0.1.0
