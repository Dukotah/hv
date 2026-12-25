# ADR-002 — Reloading the daemon on Windows without stopping agents

- **Status:** accepted and implemented. The spike (#99) is `internal/winconpty`; the
  daemon side is `internal/session` (`ptyrunner_windows.go`, `handoff_windows.go`)
  and `internal/daemon/upgrade_windows.go`, proven end to end by
  `internal/remote/upgrade_live_windows_test.go`.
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

1. (Superseded once the daemon side landed.) Keep `hv upgrade` refusing on
   Windows until the daemon side below exists and is tested end to end. The refusal no longer claims the impossible: it says
   the handoff is designed but not built, what `hv restart` costs (every agent
   is stopped and brought back with its Claude conversation; a turn in progress
   and the pane's scrollback are lost), and that under WSL `hv upgrade` keeps
   agents running.
2. Build the daemon side in a later PR, to the design below. #55 stays open
   until it lands.

## The daemon side, as built

**A ConPTY runner that can be fenced** (`internal/session/ptyrunner_windows.go`).
`session` uses its own runner on both platforms because the handoff needs to
stop a pane's output pump without killing the pane (handoff.go, "The fence").
The Windows `conptyRunner` creates the pseudoconsole with `x/conpty`, reads its
handles with `winconpty.Inspect`, pumps output, drains input, and resizes the
emulator first and then the console. Its fence: set a stop flag, then cancel the
pump's in-flight `ReadFile` (`CancelSynchronousIo` on the pump's locked OS
thread, and `CancelIoEx` on the handle) until the pump returns. A cancelled pipe
read transfers nothing, and a read that completed first is written to the
emulator before the pump sees the flag, so every byte the old daemon read is in
the snapshot and every byte it did not read is still in the pipe for the new
daemon. `TestTheConPTYFenceStopsOutputWithoutLosingIt` holds that: output
written while fenced is absent from the emulator, and present after `resume`.
A pane whose HPCON fails `Inspect` runs normally and makes `PrepareHandoff`
refuse before anything is fenced.

**Handing the handles over** (`internal/daemon/upgrade_windows.go`). Per pane:
signal, reference, conhost process, input write end, output read end, and the
agent's process handle (so the new daemon can wait for it and read its real exit
code). The old daemon starts the new `hv daemon` (this binary, this argv)
inheriting only the two ends of the protocol pipes, then `DuplicateHandle`s each
pane's handles into it through a `PROCESS_DUP_HANDLE` handle and rewrites the
handoff with their values THERE. The handoff itself (layout, grids) goes over
the pipe, length-prefixed; nothing touches disk. Handle values are only
meaningful in one process, so the handoff names the successor it was prepared
for, and a process that is not it refuses (`ErrHandoffForeign`).

**Two-phase, so a failure is always an abort** (`internal/session/handoff_windows.go`
is the successor's half).

1. Old: start the successor, fence every pane, snapshot, duplicate the handles,
   send the handoff.
2. New: adopt every pane with its output pump held at a gate, then answer `A`
   only if EVERY live pane was adopted, otherwise `N`.
3. Old: on `A`, send `G` and exit without `ClosePseudoConsole` and without
   killing anything. On `N`, a timeout, or the successor dying: kill the
   successor (closing its duplicates and nothing else), resume the pumps, keep
   serving.
4. New: on `G`, wait for the old process to be gone (its control pipe goes with
   it), open the gate, bind the named pipe, serve. With anything other than `G`
   it exits at once without closing the Mux (`ErrHandoffAbandoned`; cmd/hv's
   daemon calls `os.Exit` on it), because the old daemon still owns the agents.

If the successor dies after `G`, the agents end with it (finding 3): the same
outcome as a crashed daemon, never an orphan.

**What `hv upgrade` checks.** The Unix client proves success by the pid NOT
changing. On Windows it must change, so `DaemonUpgradeResponse.NewProcess` says
which rule applies, and success is a new pid with a later start time that
serves at least the sessions that were handed over. Fewer is reported as a loss.

**Security.** Unchanged. The client still cannot choose the binary, its
arguments or its environment: the successor is `os.Executable()` started by the
daemon itself, under the daemon's own token. Only the two protocol-pipe ends are
inheritable, and only for the `CreateProcess` call; the panes' handles are
duplicated into that one process by handle, never made inheritable. The new
daemon creates its named pipe with the same protected DACL and one-user rule.

**Tests** (all on `windows-latest`):

- `internal/remote/upgrade_live_windows_test.go`: two real daemon processes and a
  `cmd.exe` agent. After `hv upgrade`: a new daemon pid, the old one gone, the
  same agent pid, the screen carried, typed input runs, a resize reaches the
  console (`mode con` reports the new width).
- `internal/daemon/upgrade_windows_test.go`: a successor that exits without
  answering is an abort (the panes resume, the daemon does not exit); a missing
  binary is refused before anything is fenced.
- `internal/session/handoff_windows_test.go`: the fence, and a pane that cannot
  be fenced refused by name with nothing left quiesced.
- `internal/winconpty`: the survival findings, including that killing the last
  holder ends the agent.

By hand on Windows 11 with the real `hv.exe` under `HV_INSTANCE`: two upgrades
in a row with the agent pid unchanged and its screen intact, input after each;
then the daemon was killed outright and the agent ended with it.

Not covered by a test: a pane whose HPCON fails `Inspect` (no way to make
Windows produce one); the code path refuses before fencing.

## Consequences

- The code and docs no longer say a ConPTY cannot be handed over; they say what
  was measured, and `hv upgrade` works on Windows.
- The undocumented layout is confined to one small package with a checked
  entry point and a test that fails loudly if a Windows release changes it. If
  one does, `hv upgrade` refuses on that machine and `hv restart` still works.
- A daemon from before this release cannot hand over, so the first reload onto
  it is `hv restart`.
