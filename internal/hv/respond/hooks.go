package respond

import (
	"strings"

	"github.com/Dukotah/hv/internal/hv/fleet"
	"github.com/Dukotah/hv/internal/hv/hook"
	"tuios.dev/harness"
)

// HookEntries builds a [HookFunc] over hook state already in hand.
//
// It is what lets a peek on a session hv owns no pane for say "approval,
// reason unknown" rather than only "blocked": the agent's own hook reported the
// transition, and internal/hv/hook already carried harness's prompt-kind
// vocabulary into Entry.PromptKind, so the two paths say the same word for the
// same prompt.
//
// It still offers no answers. A kind is not a prompt and a hook payload is not
// a screen: there is no option list, no key for "yes", and nothing to validate
// an answer against. That refusal is the point of Phase 3b, not a gap in it.
func HookEntries(entries []hook.Entry) HookFunc {
	byID := make(map[string]hook.Entry, len(entries))
	for _, e := range entries {
		if e.SessionID == "" || e.Ended {
			continue
		}
		// Entries arrive newest first (hook.Store.Load sorts them), so the
		// first one for a session is the one to keep.
		if _, seen := byID[e.SessionID]; !seen {
			byID[e.SessionID] = e
		}
	}
	return func(sess fleet.Session) (kind, text string, ok bool) {
		e, found := byID[sess.SessionID]
		if !found || sess.SessionID == "" {
			return "", "", false
		}
		if e.State != fleet.StateNeedsInput {
			return "", "", false
		}
		kind = e.PromptKind
		if kind == "" {
			kind = harness.GuessPromptKind(e.Reason)
		}
		return kind, strings.TrimSpace(e.Reason), true
	}
}

// FromHookStore reads the hook state directory once and builds a [HookFunc]
// over it. The entries that did parse are used even when err is non-nil: one
// corrupt file may never blank the fleet (hook.Store.Load's contract).
func FromHookStore(s *hook.Store) (HookFunc, error) {
	entries, err := s.Load()
	return HookEntries(entries), err
}
