# Performance

hv's hot paths have Go benchmarks, and every pull request is compared with its
base by the `bench` workflow. This page lists what is measured, reference
numbers, and how to reproduce them.

## Running them

```sh
go test -run='^$' -bench=. -benchmem ./internal/...            # everything
go test -run='^$' -bench=Frame -benchmem ./internal/ui          # one family
scripts/bench-compare.sh origin/main                             # what CI does
```

`bench-compare.sh` needs `benchstat` (`go install
golang.org/x/perf/cmd/benchstat@latest`). It builds the base and your work tree,
runs them interleaved (`BENCH_COUNT` samples a side, default 8, at
`BENCH_TIME`, default 200ms), prints the benchstat table and applies the gate.
Results stay in `BENCH_OUT` (a temp directory by default).

## What is measured

| Benchmark | Package | What it is |
| --- | --- | --- |
| `FrameIdle/panes=N` | `ui` | a frame with N panes and no output; fails if any backend is asked for `Damage` or any cell is written |
| `FrameBusy/panes=N` | `ui` | one pane of N redraws three rows (spinner, input, status); only it may be asked for `Damage` |
| `FrameFull/panes=N` | `ui` | a full repaint: resize, split, focus change, first frame |
| `VTWrite/stream=…` | `pane` | emulator throughput for an agent TUI (`claude`), a scrolling log (`scroll`) and alternate-screen redraws (`altscreen`) |
| `VTDamageIdle`, `VTPaste` | `pane` | one `Damage` call on a quiet pane; a 64 KiB bracketed paste |
| `Fanout/subs=N` | `session` | a pane's pump publishing a 1 MiB burst in 4 KiB chunks to 1 and 8 subscribers |
| `Broadcast/clients=N` | `daemon` | the daemon turning that burst into a `pane.output` frame per attached client and encoding it |
| `MirrorApply` | `remote` | a remote client applying a Claude Code session's output to its mirror |
| `Record/stage=…` | `record` | a 1 MiB burst in 4 KiB chunks through a pane recorder: `enqueue` is the reading side (copy, timestamp, non-blocking queue), the only part between the fan-out and the queue; `encode` is asciicast encoding into a buffered file; `all` is both, through a subscription channel |
| `Geometry500Panes`, `GeometryDeepTree` | `layout` | geometry for a random 500-pane tree and a 200-level chain |
| `Inbox/agents=N` | `rank` | stamping and ranking 10, 100 and 1000 agents |
| `EncodePaste/bytes=N`, `DispatchKey`, `EncodeKey` | `input` | the paste gate on 4 KiB and 1 MiB; one keystroke |
| `Search/…` | `pane` | copy mode's search over a full 10,000-line scrollback at 120 columns: a rare literal, a literal on most lines (capped at 10,000 matches), a regular expression |

Frame benchmarks paint a 400x120 viewport over real `pane.VT` backends, with the
panes tiled as a user would arrange them. N is 1, 4, 9, 10 and 50.

The terminal streams come from `internal/benchdata`. They are **synthetic**:
deterministic bytes shaped after Claude Code's Ink renderer (a live region
erased and redrawn inside synchronized-output brackets, 24-bit colour, box
drawing), a build log, and a full-screen program. To benchmark a real recording
instead, point `HV_BENCH_STREAM` at a file of raw terminal output (for example
what `script -q` writes); `VTWrite/stream=claude` and `MirrorApply` then replay
it. Recordings are never committed: they are someone's screen.

## The CI gate

The `bench` workflow (`.github/workflows/bench.yml`) fails a pull request when a
benchmark is **both** significantly different (benchstat's Mann-Whitney U test,
p < 0.05) **and** more than 20% worse in time, B/op or allocs/op, or when
`FrameIdle` gains any allocation; and only if a second, independent pass sees the
same. The workflow's comments explain the numbers: hosted runners drift 5-10%,
the regressions worth catching are 2x, allocation counts are exact. The
benchstat table is in the job summary and the raw results are an artifact.

## Reference numbers

Measured 2026-12-24 on a 6-core Intel Core Ultra 7 258V laptop under WSL,
**while the machine was heavily loaded** (load average 25-35), at
`-benchtime=100ms`. Read the allocation columns as exact and the time columns
as an upper bound; on an idle machine or a CI runner the times are several
times lower. Regenerate them with the commands above before quoting them.

| Benchmark | time/op | B/op | allocs/op |
| --- | ---: | ---: | ---: |
| `FrameIdle/panes=1` | 167 µs | 4.7 KiB | 40 |
| `FrameIdle/panes=10` | 174 µs | 13.3 KiB | 53 |
| `FrameIdle/panes=50` | 476 µs | 42.3 KiB | 55 |
| `FrameBusy/panes=1` | 7.2 ms | 304 KiB | 1245 |
| `FrameBusy/panes=10` | 5.5 ms | 318 KiB | 359 |
| `FrameBusy/panes=50` | 3.6 ms | 467 KiB | 212 |
| `FrameFull/panes=10` | 71 ms | 5.1 MiB | 45 613 |
| `VTWrite/stream=claude` (300 KiB) | 4.2 MB/s | 5.8 MiB | 18 492 |
| `VTWrite/stream=scroll` (1 MiB) | 3.7 MB/s | 17.6 MiB | 14 013 |
| `VTWrite/stream=altscreen` | 5.1 MB/s | 462 KiB | 2 866 |
| `Fanout/subs=8` (1 MiB) | 0.11 ms | 0 | 0 |
| `Broadcast/clients=1` (1 MiB) | 61 ms | 4.1 MiB | 1 444 |
| `Broadcast/clients=8` (1 MiB) | 283 ms | 32.5 MiB | 10 415 |
| `MirrorApply` (300 KiB) | 358 ms | 5.8 MiB | 18 503 |
| `Record/stage=enqueue` (1 MiB) | 93 MB/s | 1.0 MiB | 258 |
| `Record/stage=encode` (1 MiB) | 21 MB/s | 1.0 MiB | 528 |
| `GeometryDeepTree` | 0.47 ms | 71 KiB | 17 |
| `Inbox/agents=1000` | 6.3 ms | 339 KiB | 4 |
| `EncodePaste/bytes=1048576` | 14 MB/s | 4.0 MiB | 5 |
| `DispatchKey` | 0.56 µs | 0 | 0 |

The idle frame is the number the CI gate holds hardest: it asks no backend for
`Damage` and writes no cell (the benchmark fails otherwise), and what is left is
the status line and the per-frame layout pass.

## Findings

What the first run of these benchmarks showed (#74).

Fixed, each in its own commit, numbers from benchstat at `-count=5`:

- **An idle frame copied the whole screen.** `render` split the cached frame
  into rows and joined them again to swap in the status line, on every frame,
  changed or not: 63 KiB per idle frame at one pane, 140 KiB at fifty. It now
  returns the previous frame when neither the body nor the status line changed.
  `FrameIdle` B/op fell 70-93%, and its time 52-65% at 1 to 10 panes (at 50
  the change was inside the noise).
- **Ranking copied every agent twice per comparison.** The Inbox sort compared
  `Item`s by value, and an `Item` holds a whole `fleet.Session`. Comparing
  through pointers cut `Inbox` time by 21% at 10 agents and 45-51% at 100 and
  1000. The order is unchanged.

Seen, not changed:

- **The daemon encodes each output chunk once per client.** `Broadcast` copies
  the chunk, base64-encodes it and marshals the frame for every attachment, so
  eight clients cost eight times one: 32 MiB allocated per MiB of output. The
  sequence number differs per attachment, so sharing the encoding needs a
  protocol-level change (the `Seq` outside the encoded payload); worth an issue
  if many clients attach to one busy pane.
- **The emulator dominates everything that feeds it.** `VTWrite` and
  `MirrorApply` are mostly x/vt's parser and cell storage, at 17-20 bytes
  allocated per byte of output. That is upstream's to improve.
- **A full repaint reads every cell through `PaneBackend.Cell`**, which clones
  the cell out of the emulator: about 46 000 allocations for a 400x120 screen.
  Full repaints are rare (resize, split, focus), so this is a note, not a fix.
- **What is left of an idle frame** (40-55 allocations) is the status line's
  styling, the paint pass's per-frame slot table and geometry map, and the wake
  watch's per-frame maps. Skipping the slot rebuild when the session's shape has
  not changed would remove most of it.
