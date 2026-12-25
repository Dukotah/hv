# AGENTS.md

Instructions for a coding agent working in this repository. Humans: this is the
strict, short version of [CONTRIBUTING.md](CONTRIBUTING.md).

hv is a terminal hypervisor for coding agents: a Go program (Bubble Tea v2 UI,
a per-user daemon that owns PTY/ConPTY panes) that ranks every agent on the
machine by who is waiting on the human. Read [README.md](README.md) for the
product and [docs/ROADMAP.md](docs/ROADMAP.md) for what is done and missing.

## Repo map

| Path | What it is |
| --- | --- |
| `cmd/hv` | the CLI: subcommand dispatch, daemon autostart, `-once`/`-json` output |
| `cmd/hv-awake` | Windows-side keep-awake helper for hv running under WSL |
| `internal/fleet` | domain model: `Session`, `Source`s that discover agents, `Merge` |
| `internal/rank` | pure: turns a fleet into the ranked Inbox |
| `internal/aside` | the cache file of acknowledged and snoozed agents |
| `internal/hook` | Claude Code hooks: `agent-hook` handler, state files, settings.json install/uninstall |
| `internal/actions` | everything hv does TO a session; the only package that shells out |
| `internal/ui` | the Bubble Tea Console: Inbox, pane view, grid, pickers, settings |
| `internal/input` | pure key/mouse/paste/clipboard mapping; the keymap and the paste gate |
| `internal/pane` | the VT seam (`PaneBackend`) and its `x/vt` + PTY implementation |
| `internal/layout` | pure BSP layout: splits, zoom, integer rectangles |
| `internal/session` | the integration layer: a `Manager` that owns panes and arranges them |
| `internal/daemon` | control plane: socket/pipe transport, protocol, server, client, `upgrade` handoff |
| `internal/remote` | client-side `session.Manager` that mirrors daemon-owned panes |
| `internal/respond` | peek / respond / queue: read a blocked prompt, answer it, hold messages |
| `internal/record` | records a pane to asciicast v2 in the daemon (`hv record`), and plays one back (`hv replay`) |
| `internal/roster` | remembers which agents were running so `hv restore` can bring them back |
| `internal/projects` | finds git repositories for the project picker and `hv open` |
| `internal/up` | the `hv up` file: parse with line-precise errors, check against the machine, plan, `-init` starter |
| `internal/worktree` | `hv new -worktree`: makes, finds and safely removes the git worktrees hv made |
| `internal/config` | the optional JSON config file |
| `internal/awake` | keep-awake: per-platform sleep inhibitors, honest about WSL |
| `internal/winproc` | reads the Windows process table |
| `internal/winconpty` | the handles behind a ConPTY that a successor process needs to keep it alive (#55, ADR-002) |
| `internal/e2e` | whole-stack tests against a real daemon (and a real `claude` if present) |
| `internal/platform` | small OS helpers: process groups, tree kill, WSL path translation |
| `internal/atomicio` | crash-safe file writes (temp file, fsync, rename) |
| `internal/benchdata` | deterministic terminal streams for the benchmarks; imported by tests only |

Each package has a doc comment; packages with a `roadmap.go` keep their local
rules there. Read both before changing a package.

## Commands

```sh
gofmt -l cmd internal                 # must print nothing
go vet ./...
go build ./cmd/hv ./cmd/hv-awake
go test ./...                         # -short skips the real-claude tests
GOOS=windows go vet ./...             # if you touched any platform code
```

Benchmarks: `go test -run='^$' -bench=. -benchmem ./internal/...`; the CI gate
is `scripts/bench-compare.sh origin/main` (see docs/PERFORMANCE.md).

All four of the first commands must pass before you open a PR. CI runs them on
Linux and Windows.

## Invariants

Do not break these. Each is guarded by tests; do not weaken a test to make a
change pass.

1. **Never touch the user's real daemon.** Do not run `hv kill-daemon`,
   `hv restart`, `hv upgrade` or `hv kill` against the default instance — it
   owns the user's live agents. To run a build, set `HV_INSTANCE=<something>`,
   which gives it a fully separate daemon. Tests already use temp endpoints.
2. **Multi-line paste is one paste.** Never a submit per line (the "permanent
   gate", zellij#3865). Paste markers inside pasted text are stripped, to a
   fixpoint. Tests: `TestGate*`, `TestWholeStack`, `TestPasteStrip*`.
3. **A broken source never blanks the fleet.** `Scan` returns what it parsed
   alongside its error; the last good list stays on screen.
4. **Emptiness is ignorance, not news.** A source that does not know a field
   never overwrites what another source found.
5. **`StateReason` is mandatory** and names the rule or source that decided.
6. **Merge order is precision order**: coarse sources first, the most precise
   (hooks) last. No confidence scores.
7. **Delivery is at-most-once.** No retries in `respond`; an abandoned message
   is reported, not resent.
8. **Hooks never hurt the agent.** `hv agent-hook` exits 0, prints nothing, and
   returns in well under 50ms. `hv hooks` never overwrites, reorders or removes
   a settings entry hv did not write; install→uninstall is byte-identical.
9. **A slow client never stalls a pane.** Events are dropped and the client
   resyncs from a snapshot; the PTY is never back-pressured.
10. **The control channel stays private.** Socket `0600` in a `0700` directory;
    on Windows a protected DACL for the user and SYSTEM only. Never loosen it.
11. **Asking never changes anything.** `hv ls` never starts a daemon;
    `hv keep-awake` with no mode takes no hold; `hv hooks diff` writes nothing.
12. **Honest degradation.** Never claim a state, a hold or a capability hv
    does not have; say "unknown" or "degraded" and why.
13. **Selection is pinned to a session ID**, never a row index.
14. **UI text:** truncate plain text, then style; measure in cells; colour is
    never the only signal.
15. **`docs/HV.md`'s key tables mirror the keymap.** Change both together.

## Picking up an issue

1. Pick an open issue labelled `agent-friendly` with no assignee and no recent
   "taking this" comment.
2. Comment that you are taking it, and say you are an agent (and which).
3. Work on a branch; keep the change to what the issue asks.
4. If the issue's acceptance criteria turn out to be wrong or impossible,
   comment on the issue rather than quietly doing something else.

## What a good PR looks like

- Title is a conventional commit: `fix(ui): …`, `feat(daemon): …`.
- Body: `Closes #N`, what changed and why, and **how you verified it** — paste
  the test command and its result. Say what you could not verify (for example
  Windows runtime behaviour from a Linux sandbox).
- A failing-then-passing test for every bug fix.
- `docs/HV.md` updated for any user-visible change.
- Small. One logical change.

## Do not

- Reformat, rename or reorder code you are not otherwise changing.
- Add a module dependency without an issue discussing it first.
- Move or restructure packages as a side effect of a fix.
- Delete or loosen a test, a `recover()`, a permission check or a comment that
  explains why something is the way it is, without understanding that reason.
- Edit the user's `~/.claude/settings.json` or real agent sessions while
  testing; use `hv hooks -path <tmpfile>` and `HV_INSTANCE`.
- Commit binaries, `dist/`, or anything with credentials.
