package fleet

// Package notes for internal/fleet. The project-wide plan (done, next,
// ideas, non-goals) is docs/ROADMAP.md; this file keeps only what someone
// changing discovery must know, next to the code it describes.
//
// The one rule everything here answers to: discovery exists to tell "finished,
// nothing to say" apart from "stopped, waiting on the human". Work that does
// not move that distinction forward is not fleet's work.
//
// Known limits, each tracked in docs/ROADMAP.md:
//
//   - A session hv does not own a pane for has no screen, so HarnessSource
//     reports StateUnknown for it and says why. Precise state for those comes
//     from hooks (internal/hook) or the daemon listing's status="waiting",
//     which is mapped to StateNeedsInput and is load-bearing: if a Claude Code
//     release renames it, the unrecognised value surfaces as "hv does not
//     recognise X" rather than silence.
//   - Process discovery exists for Linux (/proc, procfs.go), Windows
//     (procs_windows.go) and macOS (sysctl, procs_darwin.go). Other platforms
//     degrade to the sources that work.
//   - Session.LastChange is set by the hook source (the event's own time) and
//     otherwise stamped by the scan loop on a state transition (rank.Tracker),
//     which for a pane hv's daemon runs starts from the daemon's own clock
//     (rank.Recall), so it survives a Console reattach; Merge only moves it
//     forward. A one-shot scan (`hv -json`) has no prior
//     scan to compare with, so there it is the hook's time or nothing.
//   - "pid:<n>" is qualified with the process start time after the merge
//     (QualifyPIDs), so a reused pid cannot inherit an identity. Where no
//     source can read a start time the bare form remains.
//
// Standing invariants — do not regress these:
//
//   - A broken source may never blank the fleet. Every Scan returns what it
//     parsed ALONGSIDE its error, never nothing.
//   - Emptiness is ignorance, not news: a source that does not know a field
//     must never blank what another source found.
//   - StateReason is mandatory and quotes the deciding source, by rule. An
//     Inbox that cannot explain itself gets ignored; a wrong state that cannot
//     be traced to one rule cannot be fixed.
//   - Merge order is precision order: MergeAll(coarse..., precise...). The
//     most precise source lists last, so a stale "idle" can never overwrite a
//     live needs_input. Merge enforces no confidence ranking on purpose.
//   - No tmux server, and no tmux at all, are both silence. A red banner in
//     front of every non-tmux user is a bug, not diligence.
//   - CWD is never an identity key: many live sessions can share one CWD.
//   - Targets reads the process table once per scan, not once per pane. It
//     runs on a UI refresh; the test asserting this is a performance contract.
const roadmapPhase = 1

var _ = roadmapPhase
