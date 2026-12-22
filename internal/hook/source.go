package hook

import (
	"context"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// DefaultMaxAge is how long a hook report is believed.
//
// It is a staleness bound, not a liveness check: a session that reported
// needs_input and then died with the lid shut must not sit in the Inbox for a
// week. Two hours is long enough that a real block survives a lunch break and
// short enough that a corpse does not survive a working day. Prune and the
// Alive hook are the precise answers; this is the one that always works.
const DefaultMaxAge = 2 * time.Hour

// Source reads hook-reported state and presents it as a fleet.Source.
//
// WHERE IT GOES IN THE MERGE. fleet.MergeAll folds sources in order, coarse
// first, precise last, and later sources win on State. A hook fires on the
// transition, in the agent's own process, so it is the most precise source
// there is and belongs LAST:
//
//	fleet.MergeAll(claudeSessions, harnessSessions, hookSessions)
//
// HOW IT JOINS. fleet.Merge reconciles on ID, then SessionID, then PID. A hook
// payload carries no daemon job id and no pid, so SessionID — Claude Code's
// conversation UUID, which ClaudeSource reads from the listing's sessionId for
// BOTH background and interactive entries — is the key that joins, and it is
// the strong one: a UUID match is proof. Source also fills PID when the hook
// managed to find its agent in the process table, which closes the merge's
// documented Phase 1 gap for background sessions from the other side.
//
// Unjoined rows. A hook file for a session no source lists any more appears as
// its own row with ID "hook:<uuid>" until it is pruned. That is deliberate — a
// blocked agent the daemon forgot about is exactly what must not vanish — but
// it is also how a stale needs_input could linger, which is what MaxAge and
// Alive are for. cmd/hv should set Alive from the session ids the daemon
// listing just returned; see the wiring notes in the lane report.
type Source struct {
	// Dir is the state directory; "" means DefaultDir().
	Dir string
	// MaxAge bounds how old an entry may be; 0 means DefaultMaxAge, negative
	// means no bound.
	MaxAge time.Duration
	// Alive, when non-nil, decides whether an entry's session still exists.
	// It is the caller's knowledge, and it overrides the process check.
	Alive func(Entry) bool
	// Now is the clock, for tests; nil means time.Now.
	Now func() time.Time
}

// Name identifies this source in diagnostics.
func (s *Source) Name() string { return "hv-hooks" }

// Scan reads every live hook report.
//
// It honours fleet.Source's contract to the letter: it returns what it could
// parse ALONGSIDE any error, so one corrupt state file never blanks the fleet,
// and every session it returns carries a StateReason naming the hook event
// that produced it.
func (s *Source) Scan(ctx context.Context) ([]fleet.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store := &Store{Dir: s.Dir, Now: s.Now}
	entries, err := store.Load()
	now := s.now()
	maxAge := s.maxAge()

	live := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if e.Ended {
			continue
		}
		if e.Stale(now, maxAge) {
			continue
		}
		if s.Alive != nil {
			if !s.Alive(e) {
				continue
			}
		} else if !e.ProcessLive() {
			continue
		}
		live = append(live, e)
	}

	// Drop a pid that more than one live session claims.
	//
	// agentProcess finds the nearest ANCESTOR of the hook that looks like an
	// agent, and for a daemon-hosted background session that ancestor is the
	// daemon, which hosts every background session on the machine. A pid two
	// sessions share is by definition not either one's identity, and leaving
	// it on the Session would be worse than leaving it off: fleet.Merge uses
	// PID as a last-resort join key, so a shared pid can fold a hook report
	// onto an unrelated session, and merge then copies that pid onto the
	// survivor, where Tmux's pid→pane map would attribute the wrong pane.
	// SessionID is the strong key and is unaffected.
	shared := make(map[int]int, len(live))
	for _, e := range live {
		if e.PID > 0 {
			shared[e.PID]++
		}
	}

	out := make([]fleet.Session, 0, len(live))
	for _, e := range live {
		if e.PID > 0 && shared[e.PID] > 1 {
			e.PID = 0
		}
		out = append(out, e.Session())
	}
	return out, err
}

func (s *Source) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Source) maxAge() time.Duration {
	switch {
	case s == nil, s.MaxAge == 0:
		return DefaultMaxAge
	case s.MaxAge < 0:
		return 0
	default:
		return s.MaxAge
	}
}

// Session maps one entry onto the fleet model.
//
// What it deliberately does NOT set:
//
//   - Kind. A hook cannot tell a daemon-hosted session from an interactive
//     one, and fleet.Merge decides Kind once, by whoever knew. Guessing here
//     would take Attach away from the UI (merge rule 3).
//   - Attachable. Same reason; it only ever goes false→true.
//   - StartedAt. The hook knows when it fired, not when the agent started.
//     LastChange is the honest field for "the state changed at", and merge
//     moves it forward only.
//   - Name. The payload has no session name.
func (e Entry) Session() fleet.Session {
	s := fleet.Session{
		ID:          "hook:" + e.SessionID,
		SessionID:   e.SessionID,
		CWD:         e.CWD,
		PID:         e.PID,
		Harness:     e.Harness,
		State:       e.State,
		StateReason: e.Reason,
	}
	// Only a dialog on the session's own screen: a subagent's or a worker's may
	// be drawn somewhere else, so an idle prompt here says nothing about it.
	s.PermissionPrompt = e.State == fleet.StateNeedsInput && e.AgentID == "" &&
		(e.Event == EventPermissionRequest || (e.Event == EventNotification && e.NotificationType == "permission_prompt"))
	if e.Event == EventStop && e.PromptAt.Before(e.At) {
		s.CompletedPromptAt = e.PromptAt
	}
	if s.State == "" {
		s.State = fleet.StateUnknown
	}
	// LastChange is "when the state named here began". The hook fires ON the
	// transition, so its time is exactly that — for a state it names. An
	// event hv cannot map names no state, and its time must not become the
	// start of a state some other source decided (Merge moves LastChange
	// forward from any source).
	if s.State != fleet.StateUnknown {
		s.LastChange = e.At
	}
	if s.StateReason == "" {
		// Mandatory by contract, so it is never left to chance.
		s.StateReason = "hook " + e.Event + ": no reason recorded"
	}
	return s
}

var _ fleet.Source = (*Source)(nil)
