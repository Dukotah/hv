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
  agents (Unix). After a crash, reboot or `hv restart`, `hv restore` brings
  agents back in their folders with their Claude conversations continued.
- **Keep-awake,** including the `hv-awake` Windows helper for WSL.
- **Peek / respond / queue** (`internal/hv/respond`) as a tested library: read
  what an agent is blocked on, answer it, hold a message for a busy agent.

## Next

Known gaps, roughly in the order they hurt.

- **Exit status of a dead pane.** The client is told the pane exited, not how;
  a crash and a clean exit look the same.
- **Real pane geometry in the Console.** `session.Mux` implements neither
  `ui.PaneGeometry` nor `ui.PaneLayout`, so the pane view draws real sessions
  with its provisional tiling. The tree already knows the rectangles
  (`Mux.Rects`).
- **Repaint on a wakeup, not a tick.** The pane view polls `Damage` every 33ms.
  Subscribe, coalesce to "something changed", keep the tick as a floor.
- **Notifications** when an agent starts waiting on you, rate-limited per
  session.
- **Answering from the Inbox** using the respond library, without attaching.
- **"Waiting longest" ordering.** `Session.LastChange` is never stamped; the
  scan loop should stamp it on a state transition.
- **Ack and snooze**, keyed on `Session.ID`. Before that ships, `pid:<n>` needs
  a start-time qualifier so a reused pid cannot inherit an old ack.
- **Hook state writes on Windows.** Concurrent renames onto one state file can
  be refused; one uniquely named file per write, newest wins on read, fixes it.
- **Write deadlines** in the daemon's pane wrapper, so a pane whose input drain
  stopped cannot block a delivery forever.
- **Event coalescing** of hook storms in the daemon (`Server.Broadcast`).
- **A Windows ACL test** for the respond queue directory.
- **Hooks and reserved keys for agents other than Claude Code.** Codex, Gemini
  CLI, OpenCode and others run in hv panes and are identified by harness, but
  only Claude Code reports exact state through hooks, and the reserved-key list
  is Claude Code's.
- **Client preferences over the wire.** Layout constraints and per-pane
  scrollback size have no protocol field yet.
- **macOS.** It builds; nobody has run it, and there is no process discovery.

## Ideas

Not committed to; open an issue to discuss before building one.

- Bulk actions on a filtered set, with the count spelled out before confirming.
- Sort and group by project, by agent, by age.
- Per-session history: how long it sat blocked, how often it needed input.
- Drag a divider to resize (`layout.ResizeSplit` exists).
- Scrollback search, as an optional backend interface.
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
- **The daemon removes its socket** on a clean shutdown and takes over a stale
  one only after a failed connect.
- **Scrollback must not capture alt-screen frames.**
- **hv keeps no durable state of its own** beyond the roster of what was
  running; hook and queue state live in the cache directory and may be deleted.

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
| 4 | lifecycle: ack and snooze (not built) |
| 5a | keep-awake (`awake`) |
| 5b | configuration (a JSON file exists; keymap config does not) |
