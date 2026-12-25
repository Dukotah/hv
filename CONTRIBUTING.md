# Contributing to hv

Thanks for helping. Bug reports, fixes, docs and features are all welcome, from
people and from coding agents alike. If you are an agent, read
[AGENTS.md](AGENTS.md) too — it is the short, strict version of this page.

## Build

Go 1.26 or newer. No cgo, no other toolchain.

```sh
go build ./cmd/hv ./cmd/hv-awake
```

Cross-building is a plain `GOOS` switch, and it is the quickest way to check
Windows-only files compile from Linux or macOS:

```sh
GOOS=windows go build ./cmd/hv ./cmd/hv-awake
GOOS=windows go vet ./...
```

## Test

The same four checks CI runs:

```sh
gofmt -l cmd internal     # must print nothing
go vet ./...
go build ./cmd/hv ./cmd/hv-awake
go test ./...
```

- CI runs the suite on `ubuntu-latest` and `windows-latest`. If you cannot run
  Windows locally, cross-build and vet with `GOOS=windows` and let CI run the
  tests; say so in the PR.
- The end-to-end and paste-gate tests (`internal/e2e`, `internal/pane`)
  drive a real `claude` if one is on your `PATH`, in a throwaway `HOME`. They
  skip without it and under `-short`. A green `-short` run has not proved the
  paste gate.
- Tests never touch your real daemon: every test that needs one starts its own
  on an endpoint inside `t.TempDir()` (or a per-test pipe on Windows).

### Fuzzing

Every place hv parses bytes it did not write has a native Go fuzz target
(`func FuzzXxx` in a `fuzz_test.go`): daemon frames and payloads, the daemon's
request handlers, layout documents, snapshots, the upgrade handoff, prompt
options and whole peeks off an agent's screen, the harness screen rules, the
@-mention mask, pasted text, OSC 52, SGR mouse reports, key chords, hook
payloads and session ids, `settings.json` install/uninstall, and what
`claude agents --json`, `tmux list-panes`, `/proc/<pid>/stat` and
`kern.procargs2` return. Each one checks properties (a round trip, a bound, an
invariant from AGENTS.md), not only "did not panic".

Plain `go test` runs every target's seed corpus, including any saved crasher
under `<package>/testdata/fuzz/`. To fuzz:

```sh
go test -run='^$' -fuzz='^FuzzDecodeSnapshot$' -fuzztime=60s ./internal/pane
scripts/fuzz.sh 30s                    # every target, 30s each
scripts/fuzz.sh 2m ./internal/hook     # one package's targets
FUZZ_PARALLEL=2 scripts/fuzz.sh        # fewer workers on a busy machine
```

`go test -fuzz` takes one target at a time, which is why the script exists.
CI runs every target for 20s on each PR, split over five jobs, and for 5
minutes each night (`fuzz-nightly.yml`). When a target fails, Go writes the
input to `<package>/testdata/fuzz/FuzzXxx/`: fix the bug, and commit that file
with the fix so it replays as a regression test forever. A new parser gets a
fuzz target in the same PR, with seeds taken from real captures where hv has
them.

## Benchmarks

The hot paths have Go benchmarks: the pane view's frame (idle, one busy pane,
full repaint, at 1 to 50 panes), the emulator, output fan-out, the remote
mirror, layout, Inbox ranking and the paste gate. Run them all, or one family:

```sh
go test -run='^$' -bench=. -benchmem ./internal/...
go test -run='^$' -bench=Frame -benchmem ./internal/ui
```

To compare your branch with `main` the way CI does (interleaved runs, benchstat,
the same pass/fail rule):

```sh
go install golang.org/x/perf/cmd/benchstat@latest
scripts/bench-compare.sh origin/main      # BENCH_COUNT, BENCH_TIME to tune
```

Every pull request runs this in the `bench` workflow and fails on a clear
regression: p < 0.05 and more than 20% worse time, memory or allocations, or any
new allocation in an idle frame, seen in two passes. Absolute numbers depend on
the machine; compare columns, not runs. [docs/PERFORMANCE.md](docs/PERFORMANCE.md)
has reference numbers and what they mean. On a busy machine, add
`-benchtime=100ms` and read only the allocation columns.

## Trying a build without touching your agents

Your running `hv` daemon is what keeps your agents alive. Never kill or restart
it to test a change. Give the new build its own, fully separate daemon instead:

```sh
go build -o /tmp/hv ./cmd/hv
HV_INSTANCE=dev /tmp/hv new -- bash      # a second daemon, its own socket/pipe
HV_INSTANCE=dev /tmp/hv ls
HV_INSTANCE=dev /tmp/hv kill-daemon -f   # when done
```

On Windows: `$env:HV_INSTANCE = "dev"` before running the new binary.

## Code conventions

Read a few files near the code you are changing first; the style is consistent.

- **Comments explain why.** The code says what. A comment records the reason,
  the failure it prevents, or the alternative that was rejected — especially
  where the obvious simplification would be wrong.
- **Table-driven tests**, and tests that state a contract in their name
  (`TestHarnessSourceReturnsPartialOnProcError`, not `TestScan3`).
- **Pure where possible.** `rank`, `layout`, `input` and most of `fleet` do no
  I/O so they can be tested as assertions. Keep side effects at the edges
  (`actions`, `daemon`, `session`).
- **Platform code goes in platform files**: `_windows.go`, `_unix.go`,
  `_linux.go`, `_darwin.go`, `_other.go`, with matching `//go:build` lines.
  Pure decisions about a platform (naming, classification tables) belong in a
  file that compiles everywhere, so Linux CI can test them.
- **Errors carry their package**: `fmt.Errorf("daemon: create socket dir: %w", err)`.
- **No new heavy dependencies.** Open an issue first for any new module; the
  current set is Charm's libraries, `tuios.dev/harness`, go-winio and x/sys.
- **gofmt only.** No drive-by reformatting or renames in files you are not
  otherwise changing; it makes review and merges harder.
- **docs/HV.md mirrors the keymap.** If you change a binding, change the table
  in the same commit (`TestDocsKeyTableMatchesTheKeymap` checks the Inbox one).

## Adding a command

Every subcommand is an entry in `cmd/hv/commands.go`. main dispatches only
what is there, and `hv help`, `hv <command> -h`, the shell completion,
[docs/CLI.md](docs/CLI.md) and the man pages are all made from it, so a command
cannot be added without its help, and its help cannot be missing from the
reference.

1. Write `runThing(args []string) int`. Make its flag set with
   `newFlagSet("thing")` (the name is how its help is found; a subcommand's is
   `"group thing"`) and parse with `parseOrExit` (flags anywhere among the
   arguments), `parseNoArgs` (it takes no arguments) or `parseFlags` (flags
   stop at the first argument, as in `hv new`). Those give `-h`, `--help` and
   the "did you mean" errors; do not call `fs.Parse` yourself. Return the exit
   codes in `agentcmd.go` (`exitOK`, `exitUsage`, ...).
2. Add an entry to `commands` in `commands.go`: `Name`, `Args` (the usage line
   after the name), `Summary` (a short phrase in lower case, no full stop),
   `Long`, `Examples`, `Exit` (only the codes that mean something more than
   the shared table), `Section` and `Run`. A subcommand goes in its parent's
   `Subs`. A command other programs invoke is `Hidden`.
3. Regenerate the reference and the help goldens, and commit both:

   ```sh
   go run ./cmd/hv gen-docs
   go test ./cmd/hv -run 'TestHelpGolden|TestCLIReference' -update
   ```

`TestEveryCommandHasHelp` fails on an entry without a summary, a flag without
usage text, or a command whose `-h` does not reach its help; `TestHelpGolden`
and CI's `docs/CLI.md is current` step fail until the regenerated files are
committed.

## Commits and pull requests

- [Conventional commits](https://www.conventionalcommits.org/):
  `feat(ui): …`, `fix(daemon): …`, `docs: …`, `test: …`, `ci: …`. The scope is
  the package name.
- One logical change per PR. A refactor and a feature are two PRs.
- If an agent wrote the change, say which one in the PR description. That is
  welcome, not penalised; it helps review.

### PR checklist

- [ ] `gofmt -l cmd internal` prints nothing; `go vet ./...` is clean
- [ ] `go test ./...` passes (and `GOOS=windows go vet ./...` if you touched
      platform code)
- [ ] New behaviour has a test; a bug fix has a test that failed before it
- [ ] User-visible changes are reflected in `docs/HV.md` (and README if needed)
- [ ] A new or changed command or flag: `go run ./cmd/hv gen-docs` and the
      help goldens are regenerated ([Adding a command](#adding-a-command))
- [ ] No invariant from [AGENTS.md](AGENTS.md#invariants) is weakened

## Reporting bugs and security issues

Bugs: open an issue with the bug template; include `hv -json` output if the
Inbox is involved. Security problems: **do not** open a public issue — see
[SECURITY.md](SECURITY.md).

By contributing you agree your work is released under the [MIT License](LICENSE)
and that you will follow the [Code of Conduct](CODE_OF_CONDUCT.md).
