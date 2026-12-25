# Roadmap

hv is pre-1.0 and used daily. This page is the honest state of the project:
what works, what is known to be missing, what might come later, and what hv
will deliberately never do. Package-level notes live next to the code in each
package's `roadmap.go`; this page is the one that wins if they disagree.

Items under **Next** are good places to start contributing. Many of them have a
matching GitHub issue labelled `agent-friendly` with acceptance criteria.

## Done

- **Discovery.** Background Claude Code sessions (`claude agents --json --all`),
  interactive agents from the process table (Linux `/proc`, Windows Toolhelp)
  identified by [`tuios.dev/harness`](https://tuios.dev), and hook-reported
  state — merged so one agent is listed once and the most precise state wins.
- **The Inbox.** Ranking by who is waiting on you, the four buckets, the
  `N WAITING` badge, `-once` / `-json` for scripts.
- **Hooks for Claude Code.** `hv hooks install|status|diff|uninstall`: exact
  state on the transition, idempotent install, byte-identical uninstall, a
  one-time `.hv.bak` backup.
- **Daemon-owned panes.** PTY (ConPTY on Windows) panes behind a per-user
  daemon; `charmbracelet/x/vt` emulation; BSP layout with splits and zoom;
  snapshots and reattach; several clients on one session; a slow client is
  dropped and resynced, never allowed to stall a pane.
- **Input.** One prefix key (`ctrl+]`), everything else passes through; the
  multi-line paste gate; paste markers stripped so pasted text cannot type.
- **Native Windows.** Named-pipe control channel with a protected DACL, ConPTY,
  Windows process discovery.
- **Getting around.** Projects picker and `hv open`, tabs, the grid, mouse,
  scrollback and copy mode, a JSON config file.
- **Surviving restarts.** `hv upgrade` reloads the daemon without stopping
  agents (Unix by exec, Windows by handing the ConPTYs to a new process). After a crash, reboot or `hv restart`, `hv restore` brings
  agents back in their folders with their Claude conversations continued,
  and a split session with every pane in the layout it had (#72).
- **Keep-awake,** including the `hv-awake` Windows helper for WSL.
- **Peek / respond / queue** (`internal/respond`): read what an agent is
  blocked on, answer it, hold a message for a busy agent. `hv send -queue`,
  `hv queue` and MCP `send_to_agent` `queue` use the queue: the daemon delivers
  a held message once, at rest, and reports any it could not (#53). `hv send
  -option` answers a menu by label, including the folder-trust dialog (#37).
  `hv send` prefers a hook-reported turn state to the screen (#47).
- **The pane view** (v0.2.0): splits drawn from the real layout tree, dividers
  moved by mouse drag or `ctrl+arrow`, repaint on output instead of a poll, and
  answering a waiting agent from the Inbox with `p` and a number.
- **Recording** (unreleased, #75): `hv record start|stop|ls` records a pane
  to asciicast v2 in the daemon, off the pane's hot path (a slow disk is a
  marked gap, never a stall); `hv replay` plays it back; `record_all` records
  every pane. Files are private to the user.
- **Ack and snooze** (unreleased, #40): `m`, `z`/`Z` and `hv ack|snooze|unsnooze`
  set an agent aside until its state changes or a snooze runs out, keyed on
  `Session.ID` (process ids carry their start time, so a reused pid cannot
  inherit a mark). Marks live in a deletable cache file.

## Release plan

What the next tagged versions are for. A release is tagged only after a
playtest with real Claude Code agents on Windows; CI on Linux, Windows and
macOS must be green.

### v0.1.3 — the Console tells the truth (released 2026-12-12)

Small fixes to things the Console says that are not so. One additive protocol
field pair (`heldState`/`heldSince`).

- Help lists `R` and `X`, a failed exit is not shown with a tick, and
  `hv config` says when it rejected a broken file (#35).
- The config file is saved through `atomicio` (#26).
- Waiting and idle timers survive a Console reattach (#32).
- Claude's `@`-mention menu is not read as "working" (#33).
- A notification that could not be shown is reported, not dropped (#34).
- Restore does not bring up Claude's "This is a copy" notice (#31).
- A finished agent is not moved to "waiting on you" by Claude's `idle_prompt`
  notification (found in the release playtest).

### v0.2.0 — the pane view (released 2026-12-20)

- Real pane geometry from the layout tree (#12).
- Repaint on output, with the 33ms tick kept as a floor (#14).
- Drag a divider to resize a split (#13); the resize keys work.
- Answering from the Inbox without attaching (#39).
- A restored agent comes back at the size it had (#38), and the zoom flag is
  carried, not inferred (#52).
- Shell completions for PowerShell, bash, zsh and fish (#51).

### v0.4.0 — industry grade (released 2026-12-24)

Built and merged in one day, then playtested on Windows with real Claude Code
agents before the tag. See the changelog for every entry.

- Reload the daemon on Windows without stopping agents (#55, ADR-002).
- The overseer panel in the Inbox (the first float, part of #70).
- `hv up` / `hv down` (#76), whole split sessions restored (#72, #68).
- `hv new -worktree`, `hv doctor`, ack and snooze (#40), `hv send -queue`
  (#53) and `-option` (#37), scrollback search (#48), record and replay (#75).
- One command table behind help, completion, docs/CLI.md and man pages.
- Fuzzing of every untrusted parser (#73), which found and fixed eight bugs;
  benchmarks with a CI regression gate (#74); event coalescing (#42).
- Signed releases with SBOMs and build provenance, Scorecard, CodeQL, and
  Scoop/winget manifests (part of #50).

### v0.3.0 — the overseer (released 2026-12-22)

`hv overseer`, an agent that looks after the others under a mode hv enforces and
never touches sessions a person started, and `hv usage`. See the changelog.

### v0.2.1 — true times (released 2026-12-22)

- No duration is claimed for a state hv did not see begin.
- A declined permission prompt leaves "waiting on you" (#67).
- `hv -once` and `-json` use hv's own names (#69).

### Later, as reports come in

- Other agents: real-CLI verification, idle rules and state hooks (#4, #5,
  #6, #24).
- macOS: a first report from a real Mac, and linking a hook to its process
  (#23, #27).
- Notifications for agents hv did not start, with no Console open (#28).
- Tests for `cmd/hv` and `internal/platform` (#25, #49).
- The Inbox: time in state for every pane (#44), a
  notification for a very short turn (#45).
- Windows: winget and Scoop (#50; manifests are generated, publishing waits on
  the bucket repository and tokens in `packaging/README.md`), a Windows
  daemon that survives its own CRASH (a per-pane holder process; ADR-002
  explains why `hv upgrade` does not need one).
- Reserved keys per agent (#46).
- Floating panes (#70). The overseer panel (`` ` `` in the Inbox) is the first
  float, drawn by `internal/ui/float.go`; a float for any pane, over the tiled
  layout and moved or resized with the mouse, is the rest.

Every open task is on the
[challenge board](https://github.com/Dukotah/hv/issues/57).

## Next

Known gaps, roughly in the order they hurt.

- **A producer for `pane.state`.** `Server.Broadcast` coalesces it (#42), but
  nothing in the daemon broadcasts it yet, and the remote client drops it on
  arrival; the Inbox still reads state from hooks and screens.
- **Coalescing `layout` on the attachment path.** A resize drag sends one
  `layout` per step through each attachment's queue, which is FIFO with pane
  output and is not merged.
- **One encoding per output chunk, not one per client.** The daemon base64s
  and marshals each chunk for every attached client (`BenchmarkBroadcast`,
  docs/PERFORMANCE.md); sharing it needs `Seq` outside the encoded payload.
- **Hooks and reserved keys for agents other than Claude Code.** Codex, Gemini
  CLI, OpenCode and others run in hv panes and are identified by harness, but
  only Claude Code reports exact state through hooks, and the reserved-key list
  is Claude Code's.
- **Client preferences over the wire.** Layout constraints and per-pane
  scrollback size have no protocol field yet.
- **macOS on a real machine.** It builds, has process discovery, and its tests
  gate CI, but nobody has reported running it on a Mac (#23), and a hook is
  not yet linked to its agent process there (#27).

## Ideas

Not committed to; open an issue to discuss before building one.

- Bulk actions on a filtered set, with the count spelled out before confirming.
- Sort and group by project, by agent, by age.
- Per-session history: how long it sat blocked, how often it needed input.
- State from an agent's own transcript, only with the harness `Verify` fields
  enforced so one agent's state is never attributed to another.
- A configurable keymap and paste/clipboard caps — after the defaults are right.
- A `libghostty` backend behind the `pane.PaneBackend` seam, on the triggers
  ADR-001 names.

## Non-goals

- **Writing a VT emulator.** See [ADR-001](ADR-001-emulator-backend.md).
- **Kitty graphics.**
- **A vim-style modal layer or chord trees.** One prefix, one key.
- **Our own state classifier.** harness owns the taxonomy; hv does not write a
  second one.
- **Retrying deliveries.** Delivery is at-most-once on purpose: a retried paste
  can land in a turn nobody wrote it for, or answer an approval prompt.
- **A network control plane.** The control channel is local to one user
  account; remote use is SSH plus `hv attach`.
- **Restarting the user's daemon without asking.** It is what keeps their
  agents alive.

## Design rules cited from code

Comments in the code quote these. They are acceptance criteria, not
aspirations; a change that breaks one is a regression.

- **The permanent gate.** A multi-line paste arrives as ONE unsubmitted
  prompt, never as a submit per line (zellij#3865). Every backend and every
  input path must pass it (`TestGate*`, `TestWholeStack`).
- **Hooks never hurt the agent.** `hv agent-hook` always exits 0, prints
  nothing, and returns in under 50ms.
- **Never overwrite, reorder or remove an entry hv did not author; unknown
  entries are preserved byte-for-byte.** An install→uninstall round trip leaves
  the settings file byte-identical. The backup is taken on the FIRST rewrite of
  a file only. `hv hooks diff` is the dry run.
- **No hook storms.** `PreToolUse` / `PostToolUse` are not installed.
- **The conservative rule.** An event hv does not recognise is reported as
  unknown with its raw name, never guessed as needs_input: a false alarm trains
  people to ignore the Inbox.
- **No orphaned keep-awake,** and never hold on needs_input: a blocked agent is
  exactly when the machine should be allowed to sleep. The Windows check
  (`powercfg /requests`) is a manual release step.
- **A slow client never stalls a pane or another client.** Every path from the
  daemon to a socket is a bounded queue with a non-blocking enqueue and a
  deadline-bounded write; overflow is dropped and reported with `resync`.
- **Coalescing never reorders and never loses the last event.** Only
  change-only kinds are merged, the latest wins, a lone event and a transition
  into needs_input go at once, and nothing waits longer than
  `daemon.CoalesceWindow` (`coalesce_test.go`).
- **Untrusted bytes fail closed.** A daemon frame, a layout document, a
  snapshot, an agent's screen, a hook payload, a settings file, pasted text: a
  parser of any of them returns an error or a value, never a panic, a hang or
  an allocation sized by the input (a viewport over `pane.MaxDimension`, a
  snapshot that expands past `pane.MaxSnapshotText`). Each has a fuzz target
  with property checks (`fuzz_test.go`; CONTRIBUTING.md, "Fuzzing").
- **The daemon removes its socket** on a clean shutdown and takes over a stale
  one only after a failed connect.
- **Scrollback must not capture alt-screen frames.**
- **hv keeps no durable state of its own** beyond the roster of what was
  running; hook, queue and ack/snooze state live in the cache directory and
  may be deleted.

## What "Phase N" means in code comments

hv was built in phases, and older comments still name them. For reference:

| Phase | What it was |
| --- | --- |
| 0 | the emulator spike and [ADR-001](ADR-001-emulator-backend.md) |
| 1 (1a–1e) | the observe-only Inbox: `fleet`, `rank`, `actions`, `ui` |
| 2a | the daemon, its control socket, and the `pane` seam |
| 2b | the `x/vt` pane backend |
| 2c | `layout` |
| 2d | `input` |
| 2e | the pane view and the daemon's session handlers |
| 3a | hooks (`hook`) |
| 3b | peek / respond / queue (`respond`) |
| 4 | lifecycle: ack and snooze (`rank/aside.go`, `internal/aside`) |
| 5a | keep-awake (`awake`) |
| 5b | configuration (a JSON file exists; keymap config does not) |
