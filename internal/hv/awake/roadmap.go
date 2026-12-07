package awake

// Package-local debt notes for Phase 5a, kept in code next to the thing they
// describe, as internal/hv/fleet, internal/hv/pane and internal/hv/ui do.
//
//  1. THE UNAUTOMATABLE HALF. The roadmap's acceptance for 5a is `powercfg
//     /requests` listing an EXECUTION request while held and not listing it
//     when released. That cannot run in CI and it cannot run from WSL either,
//     so it is a documented release step, not a test. What IS tested here: the
//     mode state machine, reference counting and double-release, the agents-mode
//     linger, the WSL degraded path, and that Close releases unconditionally.
//     Nothing in this package's tests touches real power state.
//
//  2. SIGKILL, honestly. On Windows the hold is in-process
//     (SetThreadExecutionState on a locked thread), so the kernel drops it when
//     the process dies — `kill -9` is safe by construction. On Linux and macOS
//     and over the WSL bridge the hold lives in a child process, and the
//     binding is the inherited pipe (systemd-inhibit, wsl-bridge) or
//     `caffeinate -w <pid>`. Those survive SIGKILL of hv by design: the pipe's
//     write end closes, or the waited-on pid vanishes, and the child exits. The
//     one case NOT covered is SIGKILL of hv AND the child both being wedged in
//     the kernel (unkillable D-state); nothing in userspace fixes that.
//
//  3. ModeAgents reads [fleet.StateWorking] only. Idle, needs_input,
//     limit_reached and done never hold. That is not a tuning choice: a blocked
//     agent is precisely when the machine should sleep, and the roadmap says so
//     in as many words ("never acquire on needs_input").
//
//  4. WHAT THE AUDIT PASS CHANGED, and what it leaves exposed. Four holes were
//     the same bug in different clothes — claiming a hold we did not have:
//     exec.Start succeeding for a holder that then died at once ([spec]
//     .StartGrace now catches it), ModeOn never re-syncing so a holder that
//     died later was lost silently and forever ([Manager.Observe] now syncs in
//     every mode, which is why the daemon must call it on every fleet tick and
//     not only in agents mode), [Status.Line] printing "idle" while refs > 0
//     ([Status.Wanted] now says NOT held), and [Manager.Hold]'s reason
//     outliving its token. Still exposed: the start-grace window is 200ms, so a
//     holder that dies after 300ms is caught only by the next Observe tick —
//     bounded by the daemon's scan interval, never longer.
//
//  5. Still to do, for a later lane:
//     - cmd/hv-awake does not exist yet; [RunHelper] is its whole body, and the
//       orchestrator owns cmd/. Until that binary is built for GOOS=windows and
//       its /mnt/c/... path is in $HV_AWAKE_HELPER, WSL correctly reports
//       degraded rather than holding nothing quietly.
//     - No config plumbing: 5b owns config.toml, and keep-awake's mode is one
//       of the keys it should carry. [ParseMode] is deliberately strict so a
//       typo there is reported, not defaulted.
//     - Status is not yet wired into `hv status`; [Status.Line] is the line it
//       should print.
