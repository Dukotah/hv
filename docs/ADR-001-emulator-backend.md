# ADR-001 — Pane backend for `hv`

- **Status:** accepted
- **Date:** 2026-11-30
- **Stage:** initial spike & seam decision, before any pane code existed

## Context

`hv` is a terminal hypervisor for coding agents: a multiplexer whose first-class citizen is a
coding-agent pane, not a shell. The one question that decided whether this was a
weekend project or an 18-month project was whether we must write a VT emulator.

We must not. Two Go backends exist:

| Backend | What it is | Cost |
| --- | --- | --- |
| `github.com/charmbracelet/x/vt` v0.1.1 | Pure-Go emulator: `NewSafeEmulator`, `Screen`, `Scrollback`, `Damage` | none — plain `go build` |
| `go.mitchellh.com/libghostty` | Ghostty's VT core over cgo. MIT. Has `Snapshot`/`SnapshotDecoder` (serialised screen state) and `Search`/`Selection` | needs Zig, a `libghostty-vt` built from the Ghostty source tree, and `PKG_CONFIG_PATH`; Windows targets need a `zig cc` cross chain |

PTY is not a question: `github.com/charmbracelet/x/xpty` dispatches to ConPTY on
Windows and `/dev/ptmx` elsewhere behind one `NewPty(w, h)`.

## The gate

A multiplexer that renders an agent TUI *almost* right is worthless. Zellij's native
Windows port shipped with multi-line paste broken — each pasted line submitted
separately (zellij#3865) — which makes it unusable for exactly our workload. So the
decision gate was not a benchmark, it was correctness:

> Run real Claude Code inside a spike pane. Its TUI must render correctly, and a
> three-line paste must arrive as ONE three-line prompt, unsubmitted.

A throwaway spike binary did this headlessly: `xpty` + `vt.NewSafeEmulator`, then
`Render()` dumps the grid as text, so the gate is an assertion and not an opinion.
(The spike is gone; the same check now lives on as the gate tests in
`internal/pane` and `internal/e2e`.)

### Result — PASS on the pure-Go backend

- Claude Code v2.1.325's full TUI rendered correctly: truecolor SGR, the block logo,
  input-box borders, the status line, box-drawing, wide CJK, emoji.
- `em.Paste("line one\nline two\nline three")` produced one prompt of three lines.
  The input box grew from one row to three and the hint became "ctrl+g to edit in
  Vim" — proof the harness saw a single multi-line paste. Nothing was submitted.

libghostty was **not** built. With no observed fidelity gap in `x/vt`, a Zig
toolchain buys nothing today.

## Decision

1. **`x/vt` is the default and only shipped backend.** Plain `go build`, trivial
   Windows cross-compile, no C.
2. **A `PaneBackend` interface is defined anyway** (`internal/pane`), narrow enough that
   libghostty can drop in later: write bytes, resize, read a cell, dump damage,
   send keys/mouse/paste, snapshot/restore. The seam is cheap now and expensive
   to retrofit.
3. **Revisit libghostty only on a named trigger**, not on taste: a reproducible
   rendering defect `x/vt` will not fix, a need for its `Snapshot` format, or
   Kitty-graphics support becoming a goal (it is currently a non-goal).

## Consequences

- Detach/reattach repaint must be built on `x/vt`'s `Touched()`/`Damage` plus our
  own snapshot format, since we are not getting libghostty's `Snapshot` for free.
  `internal/pane` owns that format.
- The paste gate becomes a permanent CI test, not a one-off spike result. Any
  backend swap must re-pass it.

## Also settled in the spike

- **`tuios.dev/harness` (MIT) is importable and we will use it.** It is the
  detection core of tuios, published standalone "for any Go program that runs
  agents in terminals: a multiplexer, an orchestrator, a dashboard". It identifies
  which agent a process is (including through node/bun/npx wrappers) and reports
  `working` / `idle` / `needs_input` / `limit_reached` from screen tails, window
  title, OSC 9;4 progress or desktop notifications, with per-rule explanations.
  26 TOML manifests ship with it, Claude Code among them.
  This is strictly better state than `claude agents --json` (busy/idle only): it
  gives us *blocked* and *rate-limited*, which is most of the value of an Inbox.
  It makes most of hand-written state detection unnecessary.
- Dependencies only: `go-toml` + `charmbracelet/x/ansi`. No transitive weight.

## Licences

`x/vt`, `xpty`, libghostty, tuios and `tuios.dev/harness` are all MIT; tuxmux is
Apache-2.0. Ideas and code may be borrowed with attribution retained.

## Update: x/vt became charm.land/cvt (v0.1.x sweep)

`github.com/charmbracelet/x/vt` v0.1.2 is a deprecation stub pointing at
`charm.land/cvt`. cvt v1.0.0 is x/vt v0.1.1's code under a new module path with
an identical exported API, plus three emulation fixes (SGR 21 double
underline, ED 2 filling with the current background, wide characters wrapping
at the right edge). hv moved to it with no adapter changes. Its licence is
**Apache-2.0** (with a NOTICE file), not MIT: compatible with hv's MIT licence,
but binary distributions should carry its NOTICE.
