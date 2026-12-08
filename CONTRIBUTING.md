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
- The end-to-end and paste-gate tests (`internal/hv/e2e`, `internal/hv/pane`)
  drive a real `claude` if one is on your `PATH`, in a throwaway `HOME`. They
  skip without it and under `-short`. A green `-short` run has not proved the
  paste gate.
- Tests never touch your real daemon: every test that needs one starts its own
  on an endpoint inside `t.TempDir()` (or a per-test pipe on Windows).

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
- [ ] No invariant from [AGENTS.md](AGENTS.md#invariants) is weakened

## Reporting bugs and security issues

Bugs: open an issue with the bug template; include `hv -json` output if the
Inbox is involved. Security problems: **do not** open a public issue — see
[SECURITY.md](SECURITY.md).

By contributing you agree your work is released under the [MIT License](LICENSE)
and that you will follow the [Code of Conduct](CODE_OF_CONDUCT.md).
