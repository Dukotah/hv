package daemon

// Package-local notes for the daemon (built as "Phase 2a"; the phase names are
// explained in docs/ROADMAP.md). Items 1, 2 and 4 are history: the Windows pipe
// now runs in CI on windows-latest and in daily use, session and pane verbs are
// handled (handlers.go), and attachments stamp a per-pane Seq (nextSeq). They
// are kept for the reasoning they record.
//
//  1. WINDOWS WAS IMPLEMENTED BEFORE IT WAS EXERCISED. transport_windows.go is a real
//     named-pipe transport over github.com/Microsoft/go-winio, with the DACL
//     that makes it the security equal of the Unix side's 0600 socket. What it
//     has NOT had is a single Win32 call executed: it was written and reviewed
//     on Linux, where WSL exercises transport_unix.go and proves nothing about
//     the pipe path. It is compile-verified (GOOS=windows build + vet,
//     including its tests) and its naming and DACL policy are unit-tested on
//     every platform via pipename.go. The runtime tests exist and are build-
//     tagged to Windows; the first `go test ./internal/daemon/...` on real
//     Windows is the thing that turns this entry green. Treat an unexpected
//     failure there as expected work, not as a surprise.
//
//     An adversarial pass over the lane found one defect of exactly that shape
//     WITHOUT running Windows, and it is worth recording how: isPipeTaken was
//     written as errors.Is against windows.ERROR_* values, but go-winio reports
//     the create failure as *os.PathError wrapping a windows.NTStatus — a
//     different type with no Is method — so the mapping was inert and a racing
//     daemon got a raw NTSTATUS string where [Transport] requires
//     [ErrAlreadyRunning]. The classification now lives in pipename.go as a
//     numeric table, unit-tested on every platform, with the extraction pinned
//     on Windows by TestWindowsIsPipeTakenClassifiesTheRealCreateError. The
//     lesson generalises: anything about the Win32 half that reduces to a pure
//     decision belongs in pipename.go, where a Linux run can catch it.
//
//     THE TOP REMAINING RUNTIME RISK is verifyPipeOwner. Every Dial calls
//     windows.GetNamedSecurityInfo(SE_FILE_OBJECT) on a pipe name, and Listen's
//     probe treats a failure there as "a pipe exists that we cannot vouch for,
//     refuse to bind". If that call does not behave as expected on a
//     \\.\pipe\ path, the failure is not partial: the daemon cannot start and
//     no client can connect. Check it first on real Windows, before anything
//     subtler.
//
//  2. NO SESSION OR PANE STATE LIVES HERE. The verbs are defined and
//     unhandled: every pane and session verb answers [CodeUnimplemented] until
//     a later lane registers a handler with [Server.Handle]. That is what let
//     this lane land before 2b/2c/2d, and it is why there is no PTY anywhere in
//     this package's tests.
//
//  3. Deliberately unspecified, for a later lane to decide:
//     - [SessionInfo].Layout is opaque json.RawMessage. 2c defines the layout
//       tree's serialisation; the protocol carries it without a schema so that
//       2c cannot be blocked on a protocol change.
//     - [SplitDirection]'s geometry. Two names are fixed; what they do to a
//       pane tree is 2c's.
//     - Whether a daemon stop ends its panes. Shutdown here closes clients and
//       the socket and touches no process, because this package owns no
//       processes. The idle-exit timer the roadmap asks for belongs with
//       whoever owns sessions, and it should call [Server.Shutdown].
//     - Event coalescing. Done in [Server.Broadcast] (coalesce.go, #42), for
//       the change-only kinds. Nothing in production broadcasts pane.state yet;
//       layout still reaches clients through each attachment's FIFO queue,
//       where it is not merged.
//
//  4. [PaneOutputEvent].Seq is defined and nothing increments it. Whoever emits
//     output events must make it monotonic per pane, because a client uses a gap
//     in it to decide to re-fetch a snapshot instead of painting a hole.
//
//  5. The client drops events when its buffer is full rather than blocking the
//     read loop (see ClientOptions.EventBuffer). That is safe only because a
//     snapshot fetch can resync. If an event is ever added whose loss is NOT
//     recoverable by a snapshot, this policy has to change with it.
