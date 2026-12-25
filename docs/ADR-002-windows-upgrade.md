# ADR-002 — Reloading the daemon on Windows without stopping agents

- **Status:** proposed. The spike is done and passes; the daemon side is not built.
- **Date:** 2026-12-24
- **Issue:** #55

## Context

On Linux and macOS `hv upgrade` replaces the daemon's code while its agents keep
running: the daemon `execve`s itself, which keeps its pid, its children and its
PTY descriptors, and the new image adopts the panes from a handoff (layout,
grids, descriptor numbers). See `internal/session/handoff.go`.

Windows has no `execve`. `CreateProcess` always makes a new process, so a new
daemon is a different process from the old one, and whatever it adopts has to be
handed to it explicitly. Until now the code and the docs also said that a ConPTY
"is owned by the process that created it" and so cannot be handed over at all,
and `hv upgrade` on Windows refused with that reason. That claim had never been
tested.

The issue asks the question first: can the pseudoconsole and its pipes outlive
the daemon (in the daemon's successor, or in a small holder process), and what
does it cost per pane?

## What a ConPTY is made of

`CreatePseudoConsole` starts a headless `conhost.exe` and returns an `HPCON`.
In the open-source ConPTY (microsoft/terminal, `src/winconpty/winconpty.cpp`,
the code the in-box `kernelbase` is built from) the `HPCON` is a pointer to a
struct in the CALLER's heap holding three handles:

| Handle | What it is |
| --- | --- |
| `hSignal` | write end of conhost's signal pipe. `ResizePseudoConsole` writes a 6-byte packet here (`PTY_SIGNAL_RESIZE_WINDOW`, width, height); conhost treats the pipe breaking as "the console is closed" |
| `hPtyReference` | a reference to the console server, used to attach a NEW client process |
| `hConPtyProcess` | the conhost process |

The agent is attached to conhost, not to the daemon. The daemon additionally
holds its ends of the two data pipes (it writes input, it reads output).

So the `HPCON` itself cannot leave its process (it is a heap pointer), but every
kernel object behind it can: handles can be duplicated into another process or
inherited by one.

## The spike

`internal/winconpty` is the spike, kept as code with tests so the finding is
re-checked on every Windows CI run. Each test runs three real processes:

```
the test ─starts─▶ creator ─CreatePseudoConsole, starts─▶ agent (cmd.exe)
                     │
                     └─starts, inheriting handles─▶ successor
                     then exits without ClosePseudoConsole
```

The creator plays the old daemon, the successor the new one. The successor
waits until the creator has exited, then types `echo AFTER-%OS%` into the agent
(the `%OS%` means only a command that RAN can produce `AFTER-Windows_NT`, not
the echo of the typed text), resizes the console through the signal pipe to 100
columns and runs `mode con` to read the width back.

### Results (Windows 11, build 26300, and the `windows-latest` CI job)

| What the creator handed on before exiting | Agent after the creator exits |
| --- | --- |
| nothing | dead; conhost dead |
| the two data pipes | dead; conhost dead; writes fail with "The pipe is being closed" |
| data pipes + signal pipe | **alive**; input runs, output arrives, resize to 100 columns lands |
| data pipes + signal pipe + reference + conhost | **alive**; same |

Then, with the successor holding everything, the test kills the successor: the
agent and conhost both exit within seconds.

So:

1. **A live handoff is possible.** The agent outlives the process that created
   its pseudoconsole, as the same process, with the same console, if the
   successor holds the signal pipe and the data pipes. It never notices.
2. **The signal pipe is the lifeline.** The data pipes alone are not enough.
   The reference handle is not needed to keep an attached agent alive (only to
   start new processes in that console); it is handed on anyway because it
   costs nothing.
3. **No orphans, by construction.** When the last holder of the signal pipe
   dies, for any reason, conhost closes the console and the agent ends. A new
   daemon that crashes cannot leave agents running with nobody owning them.
4. **Resize works without the `HPCON`.** The successor writes the same packet
   `ResizePseudoConsole` would. (`winconpty.Resize`.)

The handoff holds both on the developer machine (`winconpty.test.exe -test.v`,
built with `GOOS=windows go test -c`, all four tests pass) and on CI.

### What it depends on, and how that is contained

Two things Windows does not document: the three-handle layout behind an `HPCON`
and the resize packet. Both have been unchanged since ConPTY shipped in Windows
10 1809, and both are in Microsoft's own open-source ConPTY. Neither is trusted
blindly: `winconpty.Inspect` reads the struct with `ReadProcessMemory` instead of
dereferencing a pointer, and accepts it only if the first handle is a pipe, the
three are distinct and the third is a process whose image is `conhost.exe` or
`OpenConsole.exe`. A Windows build that changed the layout makes `Inspect`
return `ErrLayout`, and the upgrade must then refuse exactly as it does today.
It cannot half-work.

### What it costs per pane

Nothing at run time. No holder process is needed: the handles go straight from
the old daemon to the new one, so there is no extra process per pane and no
extra copy of every output byte. A holder process per pane (the other design
the issue names) would buy one thing, surviving a daemon CRASH, and that is a
different feature with a real price: one more process per pane and every byte
relayed twice. It is not proposed here.

## Decision

1. Keep `hv upgrade` refusing on Windows until the daemon side below exists and
   is tested end to end. The refusal no longer claims the impossible: it says
   the handoff is designed but not built, what `hv restart` costs (every agent
   is stopped and brought back with its Claude conversation; a turn in progress
   and the pane's scrollback are lost), and that under WSL `hv upgrade` keeps
   agents running.
2. Build the daemon side in a later PR, to the design below. #55 stays open
   until it lands.

## Design for the daemon side

**A ConPTY runner that can be fenced.** `session` uses its own `ptyRunner` on
Unix because the handoff needs to stop a pane's output pump without killing the
pane (handoff.go, "The fence"). Windows needs the same: a `conptyRunner` that
creates the pseudoconsole itself (or takes it from `x/conpty` and `Inspect`s it),
pumps output, drains input, resizes the emulator first and then the console. Its
fence: set a stop flag, then `CancelIoEx` on the output pipe until the pump
returns. A cancelled `ReadFile` transfers nothing, and a read that completed
first is written to the emulator before the pump sees the flag, so every byte
the old daemon read is in the snapshot and every byte it did not read is still
in the pipe for the new daemon. This needs its own test with a fast writer.

**Handing the handles over.** Per pane: signal, reference, conhost process,
input write end, output read end, and the agent's process handle (so the new
daemon can wait for it and read its real exit code, which is better than the
Unix side's `wait4` on an inherited child). The old daemon duplicates them as
inheritable and starts the new `hv daemon` with exactly those handles in
`PROC_THREAD_ATTRIBUTE_HANDLE_LIST` (Go's `SysProcAttr.AdditionalInheritedHandles`),
plus one anonymous pipe carrying the encoded `Handoff`. Nothing touches disk,
as on Unix. Handle values are only meaningful in the process they were
inherited into, so the handoff names the successor it was prepared for and a
handoff read by any other process is refused (the Windows form of
`ErrHandoffForeign`).

**Two-phase, so a failure is always an abort.**

1. Old: fence every pane, snapshot, start the successor with the handles.
2. New: adopt every pane, report "adopted" on the handoff pipe. Do not pump yet.
3. Old: stop accepting, close its listener, report "go", exit without
   `ClosePseudoConsole` and without killing anything.
4. New: start the pumps, bind the named pipe (retrying while the old instances
   drain), serve.

If the successor fails to start, refuses the handoff, or dies before step 3,
the old daemon still holds its own handles, so it resumes its pumps and keeps
serving: the same contract as `Upgrader.Upgrade` on Unix. If the successor dies
after step 3, the agents end with it (finding 3), which is the same outcome as a
crashed daemon today and never an orphan.

**What `hv upgrade` checks.** The Unix client proves success by the pid NOT
changing. On Windows it must change, so the response says which rule applies,
and success is: a new pid, a later start time, and the same set of pane ids
reported by the new daemon. A different pid with missing panes is reported as
the loss it is.

**Security.** Unchanged. The client still cannot choose the binary, its
arguments or its environment: the successor is `os.Executable()` started by the
daemon itself, under the daemon's token. Handles are given by an explicit
inheritance list to that one child and nothing else; no handle is made
inheritable for longer than the `CreateProcess` call. The new daemon creates its
named pipe with the same protected DACL and the same one-user rule.

**Tests for that PR (on `windows-latest`).** A real daemon with a stand-in agent
(`cmd.exe` or a PowerShell loop) in a pane: `hv upgrade`, then the agent's pid
is unchanged, it still answers input, its screen and scrollback are intact, and
`hv upgrade` reports a new daemon pid. The abort paths: a successor that exits
before "adopted", and a handoff that fails `Inspect`, each leave the old daemon
serving with every pane still rendering. And killing the new daemon ends the
agents (no orphans).

## Consequences

- The code and docs no longer say a ConPTY cannot be handed over; they say what
  was measured.
- The undocumented layout is confined to one small package with a checked
  entry point and a test that fails loudly if a Windows release changes it.
- Until the daemon side lands, Windows users reload with `hv restart`, which is
  honest about what it loses.
