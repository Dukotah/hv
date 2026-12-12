package respond

import (
	"context"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
)

// Issue #33: Claude Code's @-mention menu is not a turn. Peek reads the screen
// as idle and not blocked, and Rest reads it as idle with a draft in the box
// (the "@test" being typed), not as working: nothing is delivered either way,
// and the reason now says why.
func TestPeekAndRestOnTheMentionMenu(t *testing.T) {
	p := peekerOn(t, screen(t, "at-menu"))
	sess := claudeSession()
	sess.State = fleet.StateIdle

	got := mustPeek(t, p, sess)
	if got.State != fleet.StateIdle || got.Blocked {
		t.Fatalf("Peek: state %q blocked %v (%s), want idle and not blocked", got.State, got.Blocked, got.Reason)
	}

	rest, err := p.Rest(context.Background(), sess)
	if err != nil {
		t.Fatal(err)
	}
	if rest.State != fleet.StateIdle || !rest.Draft || rest.AtRest {
		t.Fatalf("Rest = %+v, want idle with a draft, not at rest", rest)
	}
}
