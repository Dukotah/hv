package fleet

import "time"

// EnrichMerger folds sources into one fleet by Session.ID, with later sources
// enriching earlier ones field by field rather than replacing them whole.
//
// Three rules, and every one of them is a bug report from the shape of the data:
//
//  1. Later wins on State, because that is the point of the second source: the
//     Claude Code daemon only knows busy/idle, and harness can say needs_input.
//     StateReason travels with whichever State won, so the Inbox can always
//     name the rule that put a session there.
//  2. Emptiness never wins. A harness scan reads the process table and knows
//     nothing about SessionID, Name or Kind; a zero value from it is ignorance,
//     not news, and must not blank what the daemon listing found.
//  3. Kind and Attachable are decided once, by whoever knew. Only the daemon
//     listing can say a session is daemon-hosted and attachable; a later source
//     that guesses interactive would silently take Attach away from the UI, so
//     a set Kind is never overwritten and Attachable only ever goes false->true.
//
// Identity: prior's ID is kept, so an ID stays stable across scans even when a
// later source would have named the same session differently. Because the
// daemon calls a background session "3a5c638e" while a process scan can only
// call it "pid:1234", one ID is not enough, and Merge reconciles on three keys
// in descending order of strength:
//
//	ID         — the same name from both sources.
//	SessionID  — Claude Code's conversation UUID. Globally unique, so a match
//	             is proof, and it is the key that joins a daemon-named session
//	             to a source that can read the agent's own session id.
//	PID        — last resort, and only when neither of the above matched.
//
// Deliberately NOT a key: CWD. On a real machine every session can share one
// working directory (six did on the machine this was written on), so a CWD
// join would silently attribute one agent's state to another. A wrong join is
// worse than a duplicate row: a duplicate is visibly odd, a wrong join is a
// confident lie about who is waiting on the human.
//
// Known Phase 1 gap, and it is a data limitation rather than a merge bug:
// `claude agents --json --all` emits NO pid and NO reachable process identity
// for a kind=background entry (verified against the live CLI). So a running
// background session the daemon names "3a5c638e" and a process scan names
// "pid:1234" share none of the three keys and appear twice until some source
// can report one of them. HarnessSource therefore cannot refine a background
// session's state in Phase 1, only an interactive one's — which is the common
// case and the one the Inbox is for. Phase 2, which owns the pane, closes it;
// so does reading the daemon's control dir (/tmp/cc-daemon-<uid>/<id>/) if it
// turns out to carry a pid. Whoever closes it should delete this paragraph.
type EnrichMerger struct{}

// Merge implements Merger.
func (EnrichMerger) Merge(prior, next []Session) []Session { return Merge(prior, next) }

var _ Merger = EnrichMerger{}

// Merge folds next into prior. See EnrichMerger for the precedence rules.
func Merge(prior, next []Session) []Session {
	out := make([]Session, len(prior))
	copy(out, prior)

	byID := make(map[string]int, len(out))
	bySession := make(map[string]int, len(out))
	byPID := make(map[int]int, len(out))
	first := func(m map[string]int, k string, i int) {
		if k == "" {
			return
		}
		if _, seen := m[k]; !seen {
			m[k] = i
		}
	}
	for i, s := range out {
		if s.ID != "" {
			byID[s.ID] = i
		}
		first(bySession, s.SessionID, i)
		if s.PID > 0 {
			if _, seen := byPID[s.PID]; !seen {
				byPID[s.PID] = i
			}
		}
	}

	for _, n := range next {
		i, ok := -1, false
		if n.ID != "" {
			i, ok = byID[n.ID]
		}
		if !ok && n.SessionID != "" {
			i, ok = bySession[n.SessionID]
		}
		if !ok && n.PID > 0 {
			i, ok = byPID[n.PID]
		}
		if !ok {
			if n.ID == "" {
				// Nothing to key off: a session with no ID cannot be acted on
				// and cannot be matched on a later scan.
				continue
			}
			out = append(out, n)
			idx := len(out) - 1
			byID[n.ID] = idx
			first(bySession, n.SessionID, idx)
			if n.PID > 0 {
				if _, seen := byPID[n.PID]; !seen {
					byPID[n.PID] = idx
				}
			}
			continue
		}
		out[i] = enrich(out[i], n)
		// An enrichment can teach us a key the prior session did not have, so
		// index it: a third source naming the same session by that key must
		// land on this row rather than appending a duplicate.
		first(bySession, out[i].SessionID, i)
		if out[i].PID > 0 {
			if _, seen := byPID[out[i].PID]; !seen {
				byPID[out[i].PID] = i
			}
		}
	}
	return out
}

// releaseAfter is how much newer than a hook's report a screen reading must be
// before it can contradict it. The hook fires as the dialog is being drawn, so
// a screen read in the same moment may still show the box the dialog replaces.
const releaseAfter = 3 * time.Second

// Released reports whether screen shows that the permission dialog hook
// reported has been answered. Claude Code fires no hook when the human
// declines, so the report would otherwise stand until the next prompt.
//
// It is narrow on purpose, because dropping a real needs_input is the worst
// thing hv can do: only a permission dialog (which is always drawn on the
// agent's own screen), and only against a rule that positively read the idle
// prompt box, later than the hook fired. An unread or unrecognised screen
// releases nothing.
func Released(screen, hook Session) bool {
	return hook.State == StateNeedsInput && hook.PermissionPrompt && !hook.LastChange.IsZero() &&
		screen.State == StateIdle && !screen.ScreenAt.IsZero() &&
		screen.ScreenAt.Sub(hook.LastChange) >= releaseAfter
}

// enrich applies one later session over an earlier one.
func enrich(base, add Session) Session {
	// ID is identity: the earlier source named it and the planned ack/snooze
	// lifecycle hangs off that name.
	if base.ID == "" {
		base.ID = add.ID
	}

	base.SessionID = firstNonEmpty(add.SessionID, base.SessionID)
	base.Name = firstNonEmpty(add.Name, base.Name)
	base.CWD = firstNonEmpty(add.CWD, base.CWD)
	base.Harness = firstNonEmpty(add.Harness, base.Harness)
	base.TmuxTarget = firstNonEmpty(add.TmuxTarget, base.TmuxTarget)

	// Kind: whoever knew, decided. See rule 3.
	if base.Kind == "" {
		base.Kind = add.Kind
	}
	// Attachable: only ever gained. A source that cannot tell reports false.
	base.Attachable = base.Attachable || add.Attachable

	if add.PID > 0 {
		if add.PID != base.PID {
			// A start time describes one process; a different pid makes the
			// old one meaningless.
			base.ProcStart = time.Time{}
		}
		base.PID = add.PID
	}
	if !add.ProcStart.IsZero() {
		base.ProcStart = add.ProcStart
	}
	if base.StartedAt.IsZero() {
		base.StartedAt = add.StartedAt
	}
	if Released(base, add) {
		// The report's state and its time are both about a dialog that is gone.
		return base
	}
	if add.LastChange.After(base.LastChange) {
		base.LastChange = add.LastChange
	}

	// State: later wins, unless the later source has no opinion. An unknown
	// state is the absence of information and may not overwrite a real one.
	if add.State != "" && add.State != StateUnknown {
		base.State, base.StateReason = add.State, add.StateReason
		base.CompletedPromptAt = add.CompletedPromptAt
		base.ScreenAt, base.PermissionPrompt = add.ScreenAt, add.PermissionPrompt
	} else if base.State == "" || base.State == StateUnknown {
		base.State = StateUnknown
		base.StateReason = firstNonEmpty(base.StateReason, add.StateReason)
	}
	return base
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// MergeAll folds a whole scan, in precedence order: the first source is the
// base, each later one enriches. Callers list the coarse source first and the
// precise one last.
func MergeAll(results ...[]Session) []Session {
	var out []Session
	for _, r := range results {
		out = Merge(out, r)
	}
	return out
}
