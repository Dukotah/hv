package respond

import (
	"context"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
)

// hookSays is a TurnFunc that reports one state for every session.
func hookSays(st fleet.State, why string) TurnFunc {
	return func(context.Context, fleet.Session) (fleet.State, string, bool) { return st, why, true }
}

// Issue #47: a hook-reported Stop decides that the turn ended, even when the
// screen still looks busy (a spinner line and "esc to interrupt" left drawn).
func TestRestHookIdleBeatsABusyLookingScreen(t *testing.T) {
	p := peekerOn(t, screen(t, "working"))
	p.Turn = hookSays(fleet.StateIdle, "Stop: the agent reached the end of its turn")

	r, err := p.Rest(context.Background(), claudeSession())
	if err != nil {
		t.Fatal(err)
	}
	if !r.AtRest || r.State != fleet.StateIdle {
		t.Fatalf("Rest = %+v, want at rest on the hook's word", r)
	}
	if !strings.Contains(r.Reason, "hook reports idle") || !strings.Contains(r.Reason, "empty input box") {
		t.Errorf("Reason = %q, want it to name the hook as the source and the box as checked", r.Reason)
	}

	// Without the hook, the same screen is working: today's behaviour.
	p.Turn = nil
	r, _ = p.Rest(context.Background(), claudeSession())
	if r.AtRest || !strings.Contains(r.Reason, "screen rule") {
		t.Fatalf("without a hook Rest = %+v, want the screen's working reading", r)
	}
}

func TestRestHookWorkingBeatsAnIdleLookingScreen(t *testing.T) {
	p := peekerOn(t, screen(t, "idle"))
	p.Turn = hookSays(fleet.StateWorking, "UserPromptSubmit: the human submitted a prompt")

	r, err := p.Rest(context.Background(), claudeSession())
	if err != nil {
		t.Fatal(err)
	}
	if r.AtRest || r.State != fleet.StateWorking {
		t.Fatalf("Rest = %+v, want not at rest on the hook's word", r)
	}
	if !strings.Contains(r.Reason, "hook reports working") {
		t.Errorf("Reason = %q, want it to name the hook", r.Reason)
	}
}

// The draft check is the screen's, whatever the hook says.
func TestRestHookIdleStillRefusesADraft(t *testing.T) {
	p := peekerOn(t, screen(t, "idle-typed"))
	p.Turn = hookSays(fleet.StateIdle, "Stop")

	r, _ := p.Rest(context.Background(), claudeSession())
	if r.AtRest || !r.Draft || !strings.Contains(r.Reason, "unsent text") {
		t.Fatalf("Rest = %+v, want a draft refusal", r)
	}
}

// A menu on the screen outranks a hook's idle: a form drawn after the Stop
// (no hook fires for it) would be answered by whatever was typed.
func TestRestHookIdleDoesNotTypeIntoAMenu(t *testing.T) {
	for _, name := range []string{"permission", "form-above-box", "trust-folder"} {
		t.Run(name, func(t *testing.T) {
			p := peekerOn(t, screen(t, name))
			p.Turn = hookSays(fleet.StateIdle, "Stop")
			r, _ := p.Rest(context.Background(), claudeSession())
			if r.AtRest {
				t.Fatalf("Rest = %+v, want a menu on the screen to keep the agent from rest", r)
			}
			if !strings.Contains(r.Reason, "hook reports idle") || !strings.Contains(r.Reason, "needs_input") {
				t.Errorf("Reason = %q, want both readings named", r.Reason)
			}
		})
	}
}

// With the hook deciding, the box must actually be seen: a screen with no box
// on it is not a place to paste.
func TestRestHookIdleNeedsToSeeTheBox(t *testing.T) {
	p := peekerOn(t, []string{"some output", "with no input box drawn at all"})
	p.Turn = hookSays(fleet.StateIdle, "Stop")
	r, _ := p.Rest(context.Background(), claudeSession())
	if r.AtRest || !strings.Contains(r.Reason, "cannot find the input box") {
		t.Fatalf("Rest = %+v, want a refusal for an unseen box", r)
	}
}

// Claude Code sends Notification(idle_prompt) a minute after a turn ends, which
// the hook records as needs_input. Found playtesting #53 against Claude Code
// 2.1.354: honouring it refused every agent left idle for a minute. A hook's
// needs_input leaves the decision to the screen, which shows whether a prompt
// is really there.
func TestRestHookNeedsInputDefersToTheScreen(t *testing.T) {
	p := peekerOn(t, screen(t, "idle"))
	p.Turn = hookSays(fleet.StateNeedsInput, "hook Notification(idle_prompt): the agent has been idle at its prompt")
	r, _ := p.Rest(context.Background(), claudeSession())
	if !r.AtRest || !strings.Contains(r.Reason, "screen rule") {
		t.Fatalf("Rest = %+v, want the screen's idle reading", r)
	}
	p = peekerOn(t, screen(t, "permission"))
	p.Turn = hookSays(fleet.StateNeedsInput, "PermissionRequest")
	if r, _ := p.Rest(context.Background(), claudeSession()); r.AtRest {
		t.Fatalf("Rest = %+v on a permission prompt", r)
	}
}

// An unknown or absent hook reading is no reading: the screen decides.
func TestRestHookUnknownFallsBackToTheScreen(t *testing.T) {
	p := peekerOn(t, screen(t, "idle"))
	p.Turn = hookSays(fleet.StateUnknown, "SessionStart")
	r, _ := p.Rest(context.Background(), claudeSession())
	if !r.AtRest || !strings.Contains(r.Reason, "screen rule") {
		t.Fatalf("Rest = %+v, want the screen's idle reading", r)
	}
	p.Turn = func(context.Context, fleet.Session) (fleet.State, string, bool) { return "", "", false }
	r, _ = p.Rest(context.Background(), claudeSession())
	if !r.AtRest || !strings.Contains(r.Reason, "screen rule") {
		t.Fatalf("Rest = %+v, want the screen's idle reading", r)
	}
}
