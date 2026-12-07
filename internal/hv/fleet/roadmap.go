package fleet

// ROADMAP — internal/hv/fleet, written at the close of Phase 1.
//
// Documentation only; it lives in a .go file so it compiles, gets reviewed with
// the code, and cannot rot unnoticed in a directory nobody opens. The repo-wide
// phase plan is docs/ROADMAP.md; this file covers discovery alone and is written
// against what the live tools on this machine were actually observed to do.
//
// The one rule everything below answers to: discovery exists to tell "finished,
// nothing to say" apart from "stopped, waiting on the human". Any work that does
// not move that distinction forward is not fleet's work.
//
// ---------------------------------------------------------------------------
// 1. Phase 1 debt — small, known, and cheap. Clear before Phase 2 lands.
// ---------------------------------------------------------------------------
//
//	1a. STATE IS UNKNOWN FOR EVERY HARNESS-DISCOVERED SESSION, by construction,
//	    and this is the single biggest hole in the product thesis. Every
//	    Registry state API (Classify, ClassifyTitle, ClassifyOSC,
//	    ClassifyNotify) takes TEXT — a screen tail, a window title, an OSC
//	    progress string, a notification body — and Phase 1 owns no pane, so
//	    there is nothing to hand it. HarnessSource therefore reports
//	    StateUnknown with a reason that says exactly that, and the only live
//	    needs_input signal in Phase 1 comes from the daemon listing's
//	    status="waiting" (see 1b).
//	    The seam is already cut: HarnessSource.Screen (ScreenFunc). A
//	    pane-owning source supplies it and the existing code immediately
//	    reports working / idle / needs_input / limit_reached with the library's
//	    own rule explanation attached — that path is covered by test against a
//	    real Claude Code approval screen, so it is wired, not hoped for.
//
//	1b. THE DAEMON LISTING'S "waiting" IS CARRYING THE WHOLE INBOX. The
//	    contract specified busy/idle/done; the live CLI also emits
//	    status="waiting" with a waitingFor note, and that is the one precise
//	    thing it says. It is mapped to StateNeedsInput deliberately. Treat it
//	    as load-bearing: if a Claude Code release drops or renames it, the
//	    Inbox goes empty in Phase 1 and nothing else notices. An unrecognised
//	    status maps to StateUnknown naming the raw value, so a rename shows up
//	    as a visible "hv does not recognise X" rather than silence — that is
//	    the intended alarm. A contract test on that mapping is cheap insurance.
//
//	1c. gopsutil/v4 IS IN go.mod AND UNUSABLE. Importing
//	    gopsutil/v4/process fails the build: its transitive dependency
//	    github.com/tklauser/go-sysconf has no go.sum entry and is not in the
//	    module cache. procfs.go is the stdlib replacement (comm, argv, exe,
//	    cwd, ppid, boot-relative start time, one-pass parent map). It is
//	    Linux-only and returns a clear error elsewhere.
//	    FIX, when someone may touch go.sum: add the entry, then reimplement
//	    listProcs and childMap against gopsutil. The seams are
//	    HarnessSource.Procs and Tmux.Descendants; nothing else changes. Until
//	    then, clockTicks is hardcoded to 100, which is what go-sysconf would
//	    report on every Linux port Go supports; a wrong value skews StartedAt
//	    and never identity or state.
//
//	1d. DARWIN AND WINDOWS HAVE NO PROCESS SOURCE. ClaudeSource works
//	    everywhere (it shells out). HarnessSource and Tmux degrade to an error
//	    and zero mappings off Linux, so the Console there shows the daemon
//	    listing only. Overseer is a Windows-first project, so this is not a
//	    footnote: either 1c (gopsutil, which is cross-platform) or a
//	    per-GOOS listProcs is a prerequisite for shipping hv on Windows.
//
//	1e. Session.LastChange IS NEVER SET BY ANY SOURCE. Merge already moves it
//	    forward only, so it is ready for a writer. Nothing can fill it honestly
//	    until a source observes the same session twice, which means the
//	    Console's scan loop, not a source, should stamp it on a state
//	    TRANSITION. rank's "waiting longest" ordering is only as good as this
//	    field, so whoever wants that ordering owns this.
//
// ---------------------------------------------------------------------------
// 2. Phase 2 — the pane-owning source
// ---------------------------------------------------------------------------
//
// Phase 2 adds panes hv owns. In this package that is ONE new type satisfying
// Source, and no change to anything here:
//
//	type PaneSource struct{ ... }           // Name() "panes", Scan() its own panes
//	paneSrc.Screen -> harness classification for sessions hv owns
//
// Ordering is the whole contract: MergeAll(coarse..., precise...). A pane
// source lists LAST because its state is the most precise. Listing the daemon
// listing last would let a stale "idle" overwrite a live needs_input, which is
// precisely the bug this tool exists to fix. Merge enforces no ranking on
// purpose — a confidence score would let a resolved prompt stick in the Inbox
// forever, which is worse than a flicker.
//
// Phase 2 also closes the background-session identity gap documented on
// EnrichMerger: the daemon emits no pid for a kind=background entry, so a
// running background session can appear twice (once named "3a5c638e", once
// "pid:1234"). Merge joins on ID, then SessionID, then PID; a pane source knows
// the session id, so the SessionID key closes it with no change here.
//
// ---------------------------------------------------------------------------
// 3. Phase 3 — stop reading screens
// ---------------------------------------------------------------------------
//
// Screen rules are the last resort and the library says so: they are written
// against one agent's TUI at one version, and a rule that stops matching gives
// no answer. Two better sources exist and both are reachable from here:
//
//	3a. HOOKS / OSC. An agent that reports its own state is authoritative.
//	    harness already has ClassifyOSC (title + OSC 9;4 progress) and
//	    ClassifyNotify (notification body). Neither needs a pane — they need a
//	    transport. A Claude Code hook that posts state to an hv socket makes
//	    state push-based, and the Inbox stops being a polling artefact.
//
//	3b. THE TRANSCRIPT. Registry.TranscriptFor(id) returns where an agent keeps
//	    its own record (Claude Code: one JSON object per line, newest last) with
//	    Verify fields — cwd, version, session_id — that exist to stop a wrong
//	    join. This is the only Phase 1-shaped path to real state for a session
//	    hv does not own, and it is why 1a says "no API", not "impossible": the
//	    library exposes WHERE the file is but keeps its turn-state reader
//	    internal, so hv would own the parsing. Do this ONLY with Verify
//	    enforced. Attributing one agent's state to another session is a
//	    confident lie, where no state is merely no state.
//
// ---------------------------------------------------------------------------
// 4. Phase 4 — Overseer fusion
// ---------------------------------------------------------------------------
//
// Fleet becomes a missionctl source and Session.ID becomes the ack/snooze key.
// That is already the hard requirement on ID stability, and it is why Merge
// keeps PRIOR's ID on every join: a session that is acked must not come back
// tomorrow under a new name because a different source answered first. One
// consequence to respect: "pid:<n>" is stable only for the life of the
// process. An interactive session that restarts is a new ID and a new
// decision, correctly; but a pid reused by an unrelated process would inherit
// a stale ack. Before ack/snooze ships, the key wants a start-time
// qualifier ("pid:<n>@<startedAt>") or the SessionID as the primary key.
// Session.StartedAt is already populated from both sources for exactly this.
//
// ---------------------------------------------------------------------------
// 5. Standing invariants — do not regress these
// ---------------------------------------------------------------------------
//
//   - A broken source may never blank the fleet. Every Scan returns what it
//     parsed ALONGSIDE its error, never nothing.
//   - Emptiness is ignorance, not news: a source that does not know a field
//     must never blank what another source found.
//   - StateReason is mandatory and quotes the deciding source, by rule. An
//     Inbox that cannot explain itself gets ignored; a wrong state that cannot
//     be traced to one rule cannot be fixed.
//   - No tmux server, and no tmux at all, are both silence. A red banner in
//     front of every non-tmux user is a bug, not diligence.
//   - CWD is never an identity key. Six live sessions shared one CWD on the
//     machine this was written on.
//   - Targets reads the process table once per scan, not once per pane. It
//     runs on a UI refresh; the test asserting this is a performance contract.
const roadmapPhase = 1

var _ = roadmapPhase
