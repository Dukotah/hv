package respond

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/hook"
	"tuios.dev/harness"
)

func mustPeek(t *testing.T, p *Peeker, sess fleet.Session) Peek {
	t.Helper()
	got, err := p.Peek(context.Background(), sess)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	return got
}

func TestPeekReadsTheRealPermissionScreen(t *testing.T) {
	p := peekerOn(t, screen(t, "permission"))
	got := mustPeek(t, p, claudeSession())

	if !got.Blocked || got.State != fleet.StateNeedsInput {
		t.Fatalf("Blocked = %v, State = %q, want true/needs_input", got.Blocked, got.State)
	}
	if got.Source != SourceScreen {
		t.Errorf("Source = %q, want %q", got.Source, SourceScreen)
	}
	if got.Kind != harness.PromptKindApproval {
		t.Errorf("Kind = %q, want %q", got.Kind, harness.PromptKindApproval)
	}
	if !strings.Contains(got.Prompt, "Do you want to proceed?") {
		t.Errorf("Prompt = %q, want the question line off the screen", got.Prompt)
	}
	if got.Rule < 0 {
		t.Error("Rule = -1, want the index of the matched screen rule")
	}
	// The StateReason contract: a reading that cannot explain itself gets
	// ignored, and a wrong answer must be traceable to one rule.
	for _, want := range []string{"claude-code", "rule", "needs_input", "approval"} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("Reason = %q, want it to name %q", got.Reason, want)
		}
	}
	if len(got.Options) != 3 {
		t.Fatalf("Options = %+v, want the menu's three entries", got.Options)
	}
	if got.Options[0].Number != 1 || !strings.EqualFold(got.Options[0].Label, "Yes") {
		t.Errorf("first option = %+v, want 1 Yes", got.Options[0])
	}
	if !got.Options[0].Selected {
		t.Error("first option is not marked selected; the fixture has ❯ on it")
	}

	for _, tc := range []struct {
		action string
		option int
		keys   []string
	}{
		{harness.ActionApprove, 1, []string{"1"}},
		{harness.ActionApproveAlways, 2, []string{"2"}},
		{harness.ActionDeny, 0, []string{"esc"}},
		{harness.ActionChoose, 3, []string{"3"}},
	} {
		o, ok := got.Offer(tc.action, tc.option)
		if !ok {
			t.Errorf("%s %d was not offered; offers are %s", tc.action, tc.option, offered(got))
			continue
		}
		if strings.Join(o.Keys, ",") != strings.Join(tc.keys, ",") {
			t.Errorf("%s keys = %v, want %v", tc.action, o.Keys, tc.keys)
		}
		if !strings.Contains(o.Why, "manifest claude-code") {
			t.Errorf("%s Why = %q, want it to name the manifest rule", tc.action, o.Why)
		}
	}

	// approve_always is bound to an option, so its label must be the option's
	// own words rather than hv's paraphrase.
	always, _ := got.Offer(harness.ActionApproveAlways, 2)
	if !strings.Contains(strings.ToLower(always.Label), "don't ask again") {
		t.Errorf("approve_always label = %q, want the screen's own option text", always.Label)
	}
	if !got.Answerable() {
		t.Error("Answerable = false on a menu with four answers")
	}
}

func TestPeekDoesNotOfferApproveAlwaysOnATwoOptionMenu(t *testing.T) {
	// The guard the manifest's option prefix exists for: with no "Yes, ..."
	// option on the screen, pressing 2 would be "No".
	p := peekerOn(t, screen(t, "permission-two-option"))
	got := mustPeek(t, p, claudeSession())

	if _, ok := got.Offer(harness.ActionApproveAlways, 0); ok {
		t.Error("approve_always was offered on a menu with no \"Yes, ...\" option")
	}
	if o, ok := got.Offer(harness.ActionApprove, 1); !ok || o.Option != 1 {
		t.Errorf("approve = %+v, %v; want option 1", o, ok)
	}
	if _, ok := got.Offer(harness.ActionChoose, 2); !ok {
		t.Error("choose 2 was not offered; the screen shows option 2")
	}
	if _, ok := got.Offer(harness.ActionChoose, 3); ok {
		t.Error("choose 3 was offered for an option that is not on the screen")
	}
}

func TestPeekPlanMenuIgnoresThePlansOwnNumberedList(t *testing.T) {
	// The plan screen quotes a numbered plan directly above the menu. Reading
	// the two as one list would make "choose 2" type a plan step's number.
	p := peekerOn(t, screen(t, "plan-mode"))
	got := mustPeek(t, p, claudeSession())

	if len(got.Options) != 3 {
		t.Fatalf("Options = %+v, want only the three menu entries", got.Options)
	}
	if !strings.Contains(strings.ToLower(got.Options[0].Label), "auto-accept") {
		t.Errorf("option 1 = %q, want the menu's first entry, not the plan's", got.Options[0].Label)
	}
	// The manifest deliberately offers no bare approve here: which "yes" a
	// plan approval means is not hv's to pick.
	if _, ok := got.Offer(harness.ActionApprove, 0); ok {
		t.Error("approve was offered on the plan menu; the manifest offers only deny and choose")
	}
	if o, ok := got.Offer(harness.ActionDeny, 0); !ok || o.Option != 3 {
		t.Errorf("deny = %+v, %v; want option 3 (No, keep planning)", o, ok)
	}
}

func TestPeekReadsAFormDrawnOverTheInputBox(t *testing.T) {
	p := peekerOn(t, screen(t, "form-above-box"))
	got := mustPeek(t, p, claudeSession())

	if !got.Blocked {
		t.Fatalf("Blocked = false on a live form: %s", got.Reason)
	}
	if len(got.Options) != 3 {
		t.Errorf("Options = %+v, want the form's three entries", got.Options)
	}
	if _, ok := got.Offer(harness.ActionDeny, 0); !ok {
		t.Error("deny (esc) was not offered; the form's footer says Esc to cancel")
	}
	if got.Kind != harness.PromptKindQuestion {
		t.Errorf("Kind = %q, want question: the manifest rule names it", got.Kind)
	}
}

func TestPeekTrustFolderOffersYesAndNoByOption(t *testing.T) {
	p := peekerOn(t, screen(t, "trust-folder"))
	got := mustPeek(t, p, claudeSession())

	approve, ok := got.Offer(harness.ActionApprove, 1)
	if !ok || approve.Option != 1 {
		t.Fatalf("approve = %+v, %v; want option 1", approve, ok)
	}
	deny, ok := got.Offer(harness.ActionDeny, 0)
	if !ok || deny.Option != 2 {
		t.Fatalf("deny = %+v, %v; want option 2", deny, ok)
	}
}

func TestPeekOnAnIdleAgentIsNotBlocked(t *testing.T) {
	p := peekerOn(t, screen(t, "idle"))
	sess := claudeSession()
	sess.State = fleet.StateIdle
	got := mustPeek(t, p, sess)

	if got.Blocked {
		t.Errorf("Blocked = true on an idle screen: %s", got.Reason)
	}
	if len(got.Answers) != 0 {
		t.Errorf("Answers = %+v on an idle screen, want none", got.Answers)
	}
	if got.State != fleet.StateIdle {
		t.Errorf("State = %q, want idle", got.State)
	}
}

func TestPeekOnALimitedAgentIsBlockedWithNoAnswers(t *testing.T) {
	p := peekerOn(t, screen(t, "limit"))
	got := mustPeek(t, p, claudeSession())

	if !got.Blocked || got.State != fleet.StateLimitReached {
		t.Fatalf("Blocked = %v, State = %q, want true/limit_reached (%s)", got.Blocked, got.State, got.Reason)
	}
	if len(got.Answers) != 0 {
		t.Errorf("Answers = %+v, want none: a usage limit is not answerable from the Inbox", got.Answers)
	}
	if !strings.Contains(got.Reason, "offers no answer") {
		t.Errorf("Reason = %q, want it to say the rule offers no answer", got.Reason)
	}
}

func TestPeekWithoutAPaneIsHonestAboutWhatItCannotKnow(t *testing.T) {
	// Deliverable 4: a Phase 1 session has no pane, so there is no screen, so
	// there is no prompt and no answer. That is a documented state, not a guess.
	p := &Peeker{Registry: registry(t)}
	sess := claudeSession()
	sess.StateReason = "claude agents --json reported status=waiting"
	got := mustPeek(t, p, sess)

	if !got.Blocked {
		t.Error("Blocked = false; the fleet listing said the session waits on the human")
	}
	if got.Source != SourceNone {
		t.Errorf("Source = %q, want %q", got.Source, SourceNone)
	}
	if len(got.Answers) != 0 || len(got.Options) != 0 {
		t.Errorf("Answers = %+v, Options = %+v; nothing may be offered without a screen", got.Answers, got.Options)
	}
	for _, want := range []string{"owns no pane", "reason unknown", "claude agents --json"} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("Reason = %q, want it to say %q", got.Reason, want)
		}
	}
	if got.Rule != -1 {
		t.Errorf("Rule = %d, want -1", got.Rule)
	}
}

func TestPeekWithoutAPaneUsesHookStateForTheKind(t *testing.T) {
	entries := []hook.Entry{{
		Schema:     hook.SchemaVersion,
		SessionID:  claudeSession().SessionID,
		State:      fleet.StateNeedsInput,
		PromptKind: harness.PromptKindApproval,
		Reason:     "PermissionRequest: approve Bash: rm -rf build",
		Event:      hook.EventPermissionRequest,
	}}
	p := &Peeker{Registry: registry(t), Hook: HookEntries(entries)}
	got := mustPeek(t, p, claudeSession())

	if got.Source != SourceHook {
		t.Fatalf("Source = %q, want %q", got.Source, SourceHook)
	}
	if got.Kind != harness.PromptKindApproval {
		t.Errorf("Kind = %q, want the hook's prompt kind", got.Kind)
	}
	if len(got.Answers) != 0 {
		t.Errorf("Answers = %+v; a hook report is not a screen and offers no keys", got.Answers)
	}
	if !strings.Contains(got.Reason, "hook") || !strings.Contains(got.Reason, "no pane") {
		t.Errorf("Reason = %q, want it to credit the hook and admit there is no pane", got.Reason)
	}
}

func TestPeekIgnoresHookStateForAnEndedSession(t *testing.T) {
	entries := []hook.Entry{{
		Schema:    hook.SchemaVersion,
		SessionID: claudeSession().SessionID,
		State:     fleet.StateNeedsInput,
		Ended:     true,
	}}
	p := &Peeker{Registry: registry(t), Hook: HookEntries(entries)}
	if got := mustPeek(t, p, claudeSession()); got.Source != SourceNone {
		t.Errorf("Source = %q, want %q: an ended session's hook entry is not a live block", got.Source, SourceNone)
	}
}

func TestPeekOnAnUnidentifiedAgentSaysSo(t *testing.T) {
	p := peekerOn(t, screen(t, "permission"))
	sess := claudeSession()
	sess.Harness = ""
	got := mustPeek(t, p, sess)

	if len(got.Answers) != 0 {
		t.Errorf("Answers = %+v with no manifest to read the screen", got.Answers)
	}
	if !strings.Contains(got.Reason, "no harness manifest") {
		t.Errorf("Reason = %q, want it to say no manifest identified the agent", got.Reason)
	}
}

func TestPeekOnAScreenNoRuleMatchesRefusesToGuess(t *testing.T) {
	p := peekerOn(t, []string{"$ ls", "go.mod  go.sum", "$"})
	got := mustPeek(t, p, claudeSession())

	if len(got.Answers) != 0 {
		t.Errorf("Answers = %+v on a screen no rule matched", got.Answers)
	}
	if !strings.Contains(got.Reason, "no rule matched") {
		t.Errorf("Reason = %q, want it to say no rule matched", got.Reason)
	}
}

func TestPeekTokenTracksTheScreen(t *testing.T) {
	same := mustPeek(t, peekerOn(t, screen(t, "permission")), claudeSession())
	again := mustPeek(t, peekerOn(t, screen(t, "permission")), claudeSession())
	if same.Token != again.Token {
		t.Error("two peeks of the same prompt have different tokens")
	}
	if same.Token == "" {
		t.Fatal("Token is empty")
	}
	other := mustPeek(t, peekerOn(t, screen(t, "plan-mode")), claudeSession())
	if other.Token == same.Token {
		t.Error("two different prompts have the same token")
	}
}

func TestPeekWithNoRegistryRefuses(t *testing.T) {
	var p *Peeker
	if _, err := p.Peek(context.Background(), claudeSession()); !errors.Is(err, ErrNoRegistry) {
		t.Fatalf("err = %v, want ErrNoRegistry", err)
	}
}

func TestParseOptionsDropsChromeAndStopsAtTheLimit(t *testing.T) {
	// The last run that starts at 1 is the menu; an earlier one is the agent
	// quoting its own list.
	got := ParseOptions([]string{" 1. quoted", " 2. quoted", "prose in between", " 1. keep", " 2. going"})
	if len(got) != 2 || got[0].Label != "keep" {
		t.Fatalf("ParseOptions = %+v, want the last run that starts at 1", got)
	}
	// With no run starting at 1, the last run wins: better the menu nearest
	// the prompt than one further up the transcript.
	got = ParseOptions([]string{" 2. early", "prose", " 3. late"})
	if len(got) != 1 || got[0].Number != 3 {
		t.Fatalf("ParseOptions = %+v, want the last run", got)
	}
	if o := ParseOptions([]string{" 4. ─────"}); len(o) != 0 {
		t.Errorf("ParseOptions = %+v, want nothing: the label is box drawing", o)
	}
	var many []string
	for i := 1; i <= maxOptions+5; i++ {
		many = append(many, " "+itoa(i)+". option")
	}
	if n := len(ParseOptions(many)); n != maxOptions {
		t.Errorf("ParseOptions returned %d options, want the cap %d", n, maxOptions)
	}
}

// TestParseOptionsFollowsAWrappedLabel is Claude Code's permission menu at 80
// columns, where option 2's label wraps. The wrapped line used to end the run,
// so option 3 ("No") could not be chosen from the Inbox or `hv send`.
func TestParseOptionsFollowsAWrappedLabel(t *testing.T) {
	got := ParseOptions([]string{
		" Do you want to create hello.txt?",
		" ❯ 1. Yes",
		"   2. Yes, allow all edits during this session in this folder and remember",
		"      it (shift+tab)",
		"   3. No, and tell Claude what to do differently (esc)",
		"",
		" Esc to cancel",
	})
	if len(got) != 3 {
		t.Fatalf("ParseOptions = %+v, want 3 options", got)
	}
	if got[2].Number != 3 || !strings.HasPrefix(got[2].Label, "No") {
		t.Errorf("option 3 = %+v", got[2])
	}
	if !strings.HasSuffix(got[1].Label, "remember it (shift+tab)") {
		t.Errorf("option 2's wrapped label = %q", got[1].Label)
	}
	// A line at the number's own indentation is not a continuation: the run
	// ends there, as before.
	got = ParseOptions([]string{"  1. quoted", "  prose", "  1. keep", "  2. going"})
	if len(got) != 2 || got[0].Label != "keep" {
		t.Errorf("ParseOptions = %+v, want the last run", got)
	}
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}
