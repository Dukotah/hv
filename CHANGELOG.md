# Changelog

All notable changes to hv are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and hv uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Before 1.0, a minor
version may change commands, flags or the daemon protocol; the entry says so
when it does.

The GitHub Release for each tag also carries a commit-by-commit list generated
from conventional-commit messages.

## [Unreleased]

## [0.4.0] - 2026-12-24

The industry-grade release: `hv upgrade` on Windows, the overseer panel,
`hv up`, whole split sessions restored, worktrees, `hv doctor`, ack and snooze,
queued sends, search, recording, a generated command reference and man pages,
fuzzing and benchmarks in CI, and signed releases. Built in one day and
playtested on Windows with real Claude Code agents before the tag.

Protocol additions (`record.*`, a session's `origin`, the Windows handoff) are
additive: an older daemon answers what it knows and refuses the rest by name.
A daemon from before this release cannot hand its panes over on Windows, so
the first reload onto v0.4.0 there is `hv restart`, which stops running agents
and brings them back; from then on `hv upgrade` keeps them running. On Linux,
macOS and WSL, `hv upgrade` works from the start.

### Added

- `hv upgrade` on native Windows: the daemon hands every pane to a new daemon
  process and the agents keep running (#55). Windows has no exec, so the new
  daemon gets each pane's ConPTY handles by `DuplicateHandle` (the
  pseudoconsole's signal pipe keeps the agent alive while it changes hands) and
  the usual handoff (layout, grids) over a pipe. Two-phase: the old daemon lets
  go only after the new one has adopted every pane; any failure before that
  leaves the old daemon serving. The daemon pid changes and `hv upgrade` says
  so, checking the new daemon serves every session it was handed. Windows
  panes now run in a ConPTY runner hv owns, so their output can be paused for
  the hand-over. A Windows daemon from before this release still refuses `hv
  upgrade`, so the first reload onto it is `hv restart`. `hv version` and
  `hv doctor` now suggest `hv upgrade` on Windows too.
- The overseer panel: `` ` `` in the Inbox floats the overseer's live pane over
  the right of the list, so you can talk to it while the list stays on screen.
  Keys and pastes go to it as in any pane (one prefix key, the multi-line paste
  gate); `alt+0` or `ctrl+] w` gives the keys back to the list without closing
  it, `tab` gives them to it again, and `` ` `` closes it. With no overseer it
  offers to start one in the configured mode. It sizes the overseer to the panel
  and gives the size back when it closes. With the panel closed, the Inbox
  header marks an overseer that is waiting on you or has new output. The float
  is the first step towards floating panes (#70).
- `hv up` and `hv down` (#76): a checked-in `hv.json` describes sessions, the
  agent or command in each pane, its folder (relative to the file), an
  optional hv worktree, the split tree with ratios, the focus, and a first
  prompt. `hv up` starts what is not running, through the same layout builder
  as `hv restore`, and leaves alone what is: a session this file started, one
  somebody else started under the same name, and an agent already running in
  that folder. `-dry-run` prints the plan, `-d` does not attach, `-init`
  writes a starter file from what is running. Every problem in the file is
  reported with its line and column before anything starts. `hv down` stops
  only the sessions the file started, after asking (`-y` does not ask). JSON,
  read with the standard library; a JSON Schema for editors is in
  `docs/hv-up.schema.json`, an example in `docs/hv.example.json`.
- `hv restore`, `hv restart` and `R` bring back a split session whole: every
  pane, in the same tree with the same divider ratios, focus and zoom, at the
  session's size, each Claude pane resuming its own conversation where hv
  knows which one it was in (#72; see the next entry). The roster records
  every pane and the session's layout, and now carries a `version` field;
  roster files from v0.1.x to v0.3.0 still load and restore as before.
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
- `hv doctor [-json]`: one command for when something is off. It checks the
  daemon (reachable, same build as this `hv`, control socket or pipe private,
  stale socket), the config file (parses, unknown keys, bad values), Claude
  Code's hooks, the agent CLIs on `PATH` and their versions, the cache
  directory, keep-awake, the terminal, WSL and `hv-awake.exe`, notifications,
  and the restore list, and prints `✓`/`!`/`✗` with a fix for each. Read-only:
  it never starts, stops, restarts or upgrades a daemon and never edits
  settings. Exits `1` when any check fails.
- Ack and snooze in the Inbox (#40). `m` sets the agent under the cursor aside
  until its state changes; `z` and `Z` snooze it for 15 minutes or an hour (or
  until its state changes). The same key puts it back. A set-aside agent stays
  listed in a `SET ASIDE` section at the bottom, says `seen` or `snoozed 12m`,
  and is not counted in `N WAITING`, the tab strip or notifications; the
  daemon's notifier honours it too.
- `hv ack <agent>`, `hv snooze <agent> [duration]` (no agent: list them) and
  `hv unsnooze <agent>|-all`. `hv -json` gives a set-aside agent the bucket
  `"set aside"` and an `aside` object (`kind`, `state`, `at`, `until`).
- The marks live in `aside.json` in the cache directory, shared by the Console,
  the commands and the daemon; deleting it only brings the agents back.
- `hv send -queue <agent> <text>`, and `queue` on MCP `send_to_agent`: when the
  agent is not at rest, the text is held and the daemon delivers it once, as
  one paste and one submit, the first time the agent is at rest with an empty
  input box. Delivery is at most once and never retried; a message whose agent
  exits or whose session closes is reported `undelivered`. `hv queue` (and MCP
  `list_queued`) lists held messages and what became of recent ones;
  `hv queue cancel` (`cancel_queued`) takes one back; `hv status <agent>` and
  the `queued` field say how many are held. Queue files are per `HV_INSTANCE`.
  (#53)
- `hv send -option <label> <agent>`, and `option` on MCP `send_to_agent`:
  answer the menu on an agent's screen by naming an option. It is the scripted
  way through Claude Code's folder-trust dialog, whose options carry no numbers
  (`hv send -option "Yes, I trust this folder" api`). hv moves the cursor, checks
  on the screen that it arrived, and only then presses Enter; an option the
  menu does not list is refused. The overseer counts `option` as serious (it
  asks in `semi`) and still acts only on agents it started. (#37)
- Search in copy mode (#48): `/` and `?` search the scrollback and the screen
  towards the newest and the oldest line, `n` and `N` step through the matches,
  every match on screen is underlined and the current one is marked and
  scrolled into view. Literal text by default, smart case, `ctrl+r` in the
  prompt for a regular expression; soft-wrapped rows are rejoined and wide
  characters count as two columns. The alternate screen is never searched.
  Search is a new optional `pane.Searcher` interface; `PaneBackend` did not
  grow.
- `hv peek <agent> -grep <pattern> [-regex]` and `peek_agent`'s `grep`/`regex`
  arguments: the same search for scripts and agents, over the screen and up to
  10,000 lines of history, with matches numbered from the top of the screen.
  Unlike copy mode it searches an alternate-screen frame as it looks now, so it
  finds what `hv peek` prints for an agent such as Claude Code (#111).
- `hv record start|stop|ls <agent>` (#75): record an agent's pane to an
  [asciicast v2](https://docs.asciinema.org/manual/asciicast/v2/) file. The
  daemon records, so it goes on with no Console open, until stopped, the agent
  exits, or the file reaches its size limit (256 MiB, `"record_max_mb"`). Resizes
  are `"r"` events; output the recorder could not keep up with is dropped and
  marked with an `"m"` marker event, never blocking the pane. Off unless asked:
  per agent, or `"record_all": true` for every pane. A recording holds everything
  the agent printed, secrets included, so it is created readable by the user
  alone (`0600`; on Windows a protected DACL for the user and SYSTEM), in hv's
  cache directory unless `-o` or `"record_dir"` says otherwise, and never
  overwrites a file.
- `hv replay <file.cast> [-speed n] [-idle-limit d]` (also `hv play`): play a
  recording in the terminal. Recordings also play unchanged in asciinema and agg.
- MCP: `start_recording` and `stop_recording`. Under `hv overseer`,
  `start_recording` needs the user's OK below `auto`.
- Daemon protocol: `record.start`, `record.stop` and `record.list`, advertised as
  the `record` feature. Additive; an older daemon answers `unknown_verb` and
  `hv record` says to upgrade it.
- Sessions carry an origin label (`up:<file>` for `hv up`): `session.create`
  and the session list have an optional `origin` field, kept across
  `hv upgrade` and in the restore list. Older daemons and clients ignore it.
- `hv help <command>`, `hv <command> -h` and `hv <command> --help` print the
  same help for every command: a usage line, a one-line summary, flags,
  examples and the exit codes that mean something for it. `hv help` lists
  every command. All of it comes from one table, `cmd/hv/commands.go`, which
  main dispatches from, so a command cannot exist without its help.
- [docs/CLI.md](docs/CLI.md): the command-line reference, one section per
  command, with the exit-code table every command shares. Generated by
  `go run ./cmd/hv gen-docs` from the same table; CI fails when it is stale.
- Man pages, `hv(1)` and `hv-<command>(1)`, generated the same way and carried
  in the release archives under `man/`. The install scripts do not install
  them; `man -l man/hv.1` reads one in place.
- Release supply chain: every archive gets an SPDX SBOM (syft);
  `checksums.txt` is signed keylessly with cosign (Sigstore, GitHub OIDC) as
  `checksums.txt.sigstore.json`; and GitHub build-provenance attestations
  cover every archive and SBOM. [docs/VERIFY.md](docs/VERIFY.md) shows how to
  check a download with `cosign verify-blob` and `gh attestation verify`.
- Scoop and winget manifests, generated by GoReleaser from the Windows zips
  and installing `hv.exe` and `hv-awake.exe`. Publishing is off until the
  maintainer adds the bucket repository, the winget-pkgs fork and their token
  secrets ([packaging/README.md](packaging/README.md)); until then they are
  written to `dist/` only. Part of #50.
- OpenSSF Scorecard and CodeQL (Go) workflows.
- Native Go fuzz targets for every parser of untrusted bytes (#73), each
  asserting properties rather than only "no panic", with `scripts/fuzz.sh` to
  run them all. CI fuzzes every target for 20s on each PR and for 5 minutes
  nightly. See CONTRIBUTING.md, "Fuzzing".
- Benchmarks for the hot paths: the pane view's frame at 1 to 50 panes (idle,
  one busy pane, full repaint), the emulator, output fan-out to subscribers and
  daemon clients, the remote mirror, layout geometry, Inbox ranking and the
  paste gate. `docs/PERFORMANCE.md` has the numbers and how to reproduce them.
- A `bench` CI job that compares a pull request's benchmarks with its base on
  one runner and fails on a clear regression (p < 0.05 and over 20% worse, or
  any new allocation in an idle frame, confirmed by a second pass).
- `docs/ADR-002-windows-upgrade.md` and `internal/winconpty`: a measured answer
  to #55. A ConPTY agent outlives the process that created its pseudoconsole if
  a successor holds the signal pipe and the data pipes; with the data pipes
  alone it dies, and when the last holder is killed the agent ends with it, so
  a handoff cannot leave orphans. Windows CI runs this with real processes.

### Changed

- An unknown command (`hv stauts`) is an error, exit `2`, with the closest
  command ("did you mean"); it used to open the Console. An unknown flag says
  which flag was meant, and gives the usage line. A command that takes no
  arguments (`hv ls`, `hv config`, `hv doctor`, `hv version`, `hv restart`,
  `hv kill-daemon`, `hv upgrade`, `hv daemon`, `hv restore`, `hv mcp`,
  `hv worktree ls`) refuses one with exit `2` instead of ignoring it.
- `-h` and `--help` print on stdout, not stderr, and `hv keep-awake -h`,
  `hv overseer mode -h` and `hv worktree -h` exit `0` with help (they exited
  `2`, or took `-h` as a mode).
- Flags may follow the arguments in `hv attach`, `kill`, `open`, `ack`,
  `snooze`, `unsnooze` and `completion`, as they already could in `status`,
  `peek`, `send`, `queue` and `wait`: `hv kill api -f` was taken as two
  session names.
- `hv completion` no longer completes `agent-hook` and `overseer-gate`, which
  Claude Code runs, not people.
- The daemon coalesces change-only events (`pane.state`, `layout`) sent through
  `Server.Broadcast`: within a 50ms window (`daemon.CoalesceWindow`) a run of
  them for one pane (one session, for `layout`) is sent as the first and the
  latest. A lone event and a transition into `needs_input` are sent at once;
  nothing else waits more than the window, and nothing is reordered (#42).
- Every GitHub Action in the workflows is pinned to a full commit SHA, with
  the release as a comment; Dependabot bumps both.
- `hv send` (and `send_to_agent`) trusts a hook-reported turn state before the
  screen when hv's hooks are installed: a `Stop` means the turn ended even if
  the screen still looks busy, and a prompt submitted means it has not, even if
  the screen looks idle. The screen is still read for an unsent draft, and a
  menu on the screen still blocks typing. A hook's `needs_input` (Claude Code
  sends one a minute after a turn ends) leaves the decision to the screen. The
  `rest` reason names the source. (#47)

### Fixed

- `hv hooks` accepts a `settings.json` that starts with a UTF-8 byte-order
  mark, as Windows PowerShell 5 and some editors write it. It was refused with
  "invalid character 'ï'". The mark is kept: install writes it back, and
  install then uninstall still gives the same bytes. `hv doctor`'s hooks check
  reads such a file too. (#108)
- `hv wait -for needs_input` works, as `hv wait -h` showed it: `needs_input`
  and `limit_reached` are conditions for exactly that state, beside `waiting`
  for either. The help example is now `-for waiting`. (#109)
- Refusals name the real flag: `hv send` says `-force`, `hv kill-daemon` says
  `-f`, and kill-daemon no longer prints the protocol's `bad_request:` in
  front of the message. (#109)
- `hv queue cancel` of a message that is no longer held says what became of it
  ("message … is no longer held for api: it was delivered"), not "no such
  agent". The exit code is still 3. (#109)
- `hv worktree ls` outside a git repository says so plainly instead of
  printing git's "fatal: not a git repository". (#109)
- At 39x12 the overseer panel's "too small" message was cut off before the
  size it needs; a narrow footer now shows "panel needs 40x10". (#109)
- `hv hooks diff` prints a unified diff (`-`/`+` lines with context) instead
  of the whole proposed file under `---`/`+++` headers. (#109)
- `hv restart -h` and `hv restore -h` list their exit codes. (#109)
- `hv doctor` waits up to 15s for an agent's `--version` (aider on Windows took
  more than the old 5s cold) and says when it did not answer in time, rather
  than a bare "version unknown". (#109)
- The `-option` docs give both labels of Claude Code's trust dialog: "Yes, I
  trust this folder", and "Yes, I trust this repository" in a git repository
  or a `-worktree` agent. (#109)
- The Console footer no longer says "<agent> is back in the list" after the
  agent was set aside again from the CLI (`hv ack`, `hv snooze`).
- The overseer panel's status line ("typing into overseer · ctrl+] ? keys")
  was drawn under the panel's bottom border. The panel's box now runs to its
  last row and the line is in the Console's footer while the panel has the
  keys.
- `hv kill <unknown>` exits 3 (no such session) and names what it could not
  find; it said "no sessions" and exited 1.
- Copy mode reads a line of wide (CJK, emoji) characters as it looks: it used
  to show and copy a space after each one.
- `hv send` no longer refuses a fresh Claude Code agent when `NO_COLOR` is set.
  Its placeholder (`Try "refactor <filepath>"`) is drawn without styling then,
  so on a screen with no styling at all hv blanks that known placeholder before
  reading the box. Any other text in the box is still refused as a draft. (#66)
- Split restore without hv's hooks no longer brings every pane back on the
  same conversation (#106). The roster now learns each Claude pane's
  conversation from Claude Code's own `~/.claude/sessions/<pid>.json`, used
  only when its recorded start time matches the live process, so no hooks are
  needed on Linux, WSL and Windows; hooks fill in what those files leave
  unknown. Where a pane's conversation is still unknown (macOS, or a Claude
  Code that writes no such file), at most one pane per agent and folder
  continues the folder's latest conversation; another one starts fresh and
  says so (`alpha pane 2 (api)  started fresh (claude): its conversation could
  not be told apart from alpha pane 1 (api)'s; ...`), as does a pane whose
  `--continue` would reopen a conversation another pane resumes by id. A pane
  started fresh counts as back: `hv restore` exits `0` for it and prints how
  many started fresh, and the Console's `R` lists them.
- `hv doctor` with no daemon running counts the agents the last daemon was
  running (still in the live roster until the next daemon starts), which are
  what `hv restore` brings back; it used to say nothing was waiting right
  after `hv kill-daemon -f` (#107).
- `Server.Broadcast` no longer writes to each client in turn. A client that had
  stopped reading held every broadcast for up to the write deadline (5s), per
  stuck client. Each connection now has its own bounded queue and writer:
  overflow is dropped and reported with `resync`, and a write that misses its
  deadline drops the client, as pane output already did.
- The daemon refuses a client viewport wider or taller than 2048 cells
  (`session.create`, `pane.resize`; `attach` goes ahead without registering
  it). One frame could previously ask the daemon to size a terminal emulator
  of any size, which is an out-of-memory kill of every agent in it.
- `DecodeSnapshot` rejects a snapshot whose grid is over 2048 cells a side or
  whose run-length-encoded rows expand to more than 128 MiB of text. A few
  bytes of JSON could previously make the Inbox, `hv screen` and peek build
  gigabytes of text.
- `hv hooks uninstall` now restores a settings file byte-for-byte when it was
  empty or held an empty `"hooks": {}` before `hv hooks install`; both used to
  come back re-indented.
- Pasted text can no longer assemble a bracketed-paste marker out of the bytes
  around one that was removed. The pane's sanitiser made one pass over the
  marker list, so `ESC[20` + an 8-bit end marker + `1~` came out as a live
  `ESC[201~`, ending the paste early and typing the rest, Enter included;
  `input.EncodePaste` stopped at the first pass that removed no marker, so a
  removed NUL (`ESC[20` NUL `0~`) assembled one too. Both now strip to a
  fixpoint.
- `hv hooks install` no longer rewrites `&`, `<` and `>` in the user's own
  hook entries as `\u0026`, `\u003c`, `\u003e`. A Stop hook such as
  `cd web && npm test` came back escaped after an install (valid JSON, but not
  the user's bytes), and an uninstall could not then restore the original.
  Install over an event with an empty array is now a no-op the second time
  (it used to move that event to the end on every run, so `hv hooks status`
  never said current).
- One `claude agents --json` entry with a field of an unexpected type (an `id`
  that is a number) no longer drops every background session from the Inbox;
  that entry is reported and skipped.
- A layout document whose constraints exceed 2048 cells is rejected. At the
  extreme they overflowed the minimum-size sums, and geometry then squeezed
  panes below their minimum in a container it claimed was big enough.
- Restore no longer drops a split pane without saying so. A pane that cannot
  come back is named with the reason (`alpha: 2 of 3 panes back`), its
  siblings still come back, and `hv restore` exits 1 and keeps the list (#68).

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

[Unreleased]: https://github.com/Dukotah/hv/compare/v0.4.0...HEAD
[0.4.0]: https://github.com/Dukotah/hv/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Dukotah/hv/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/Dukotah/hv/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/Dukotah/hv/compare/v0.1.3...v0.2.0
[0.1.3]: https://github.com/Dukotah/hv/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/Dukotah/hv/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/Dukotah/hv/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/Dukotah/hv/releases/tag/v0.1.0
