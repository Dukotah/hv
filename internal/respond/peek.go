package respond

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Dukotah/hv/internal/fleet"
	"tuios.dev/harness"
)

// Source says where a peek's reading came from, and therefore how much it can
// honestly claim.
type Source string

const (
	// SourceScreen is a pane hv owns: the screen was read and a harness
	// manifest rule matched it, so the prompt line, the options and the answers
	// are all real.
	SourceScreen Source = "screen"
	// SourceHook is an agent's own hook report: it says a block happened and
	// what kind, but it carries no screen, so there are no options and no
	// answers. See internal/hook.
	SourceHook Source = "hook"
	// SourceNone is the honest nothing: no pane, no hook, only the fleet
	// listing's word that the session is waiting. Blocked may be true with
	// Reason "blocked, reason unknown"; nothing may be typed.
	SourceNone Source = "none"
)

// Offer is one answer a peek found available.
//
// Keys are harness key names in the order they are typed (harness's own
// vocabulary: enter, esc, tab, space, the arrows, backspace, or one printable
// character). Bytes is what harness says those keys send, carried for
// diagnostics and for a caller writing straight to a PTY; hv's own delivery
// path does not use it, because a PaneBackend owns key encoding (ADR-001, and
// Phase 2d).
//
// Why names the manifest rule and the part of its [answers] block that produced
// the offer, so an answer that turns out wrong is traceable to one line of one
// manifest.
type Offer struct {
	Action string   `json:"action"`
	Label  string   `json:"label"`
	Option int      `json:"option,omitempty"`
	Keys   []string `json:"keys,omitempty"`
	Bytes  []byte   `json:"bytes,omitempty"`
	Why    string   `json:"why"`
}

// Peek is what an agent is blocked on and what may be sent to it.
type Peek struct {
	// ID and SessionID are the fleet session's identifiers, copied so a peek
	// can be passed around on its own.
	ID        string `json:"id"`
	SessionID string `json:"session_id,omitempty"`
	Harness   string `json:"harness,omitempty"`

	// Blocked is whether a human is being waited for. It can be true with no
	// Answers at all — that is the whole point of SourceNone.
	Blocked bool        `json:"blocked"`
	State   fleet.State `json:"state"`
	Source  Source      `json:"source"`

	// Kind is harness's word for the block: approval, question or auth
	// (harness.PromptKind*). Empty when nothing said.
	Kind string `json:"kind,omitempty"`
	// Prompt is the prompt line harness read, cleaned
	// (harness.Registry.RulePrompt). Empty when the rule matched on patterns
	// alone.
	Prompt string `json:"prompt,omitempty"`
	// Rule is the index of the screen rule that matched, or -1.
	Rule int `json:"rule"`
	// Lines is what hv read: the rule's own region of the screen, or the inside
	// of the dialog for a show = "dialog" rule. It is the evidence behind the
	// reading and is what a UI should show under the prompt.
	Lines []string `json:"lines,omitempty"`

	// Options are the numbered choices on the screen, lowest first.
	Options []Option `json:"options,omitempty"`
	// Answers are the available answers. Respond sends one of these and
	// nothing else.
	Answers []Offer `json:"answers,omitempty"`

	// Reason is why this reading says what it says, in harness's own words.
	// Mandatory, by the same contract as fleet.Session.StateReason: a reading
	// that cannot explain itself gets ignored, and a wrong one must be
	// traceable to one rule.
	Reason string `json:"reason"`

	// Token is a digest of everything above that an answer depends on. Respond
	// requires the token of a fresh peek to match the one the human was shown.
	Token string `json:"token"`
}

// Answerable reports whether anything may be sent for this peek.
func (p Peek) Answerable() bool { return p.Blocked && len(p.Answers) > 0 }

// Offer returns the offer for an action, and for the choose action the one for
// that option number.
func (p Peek) Offer(action string, option int) (Offer, bool) {
	for _, o := range p.Answers {
		if o.Action != action {
			continue
		}
		if action == harness.ActionChoose && o.Option != option {
			continue
		}
		return o, true
	}
	return Offer{}, false
}

// HookFunc reports what an agent's own hook last said about a session: the
// prompt kind in harness's vocabulary and the message text, if any. It lets a
// peek on a session hv owns no pane for say "approval, reason unknown" instead
// of only "blocked". nil means no hook state is available.
type HookFunc func(sess fleet.Session) (kind, text string, ok bool)

// Peeker reads what an agent is blocked on.
//
// Registry is mandatory. Screen is the pane's screen tail, exactly as
// fleet.HarnessSource takes it — nil in Phase 1 and for any session hv does not
// own, which is what makes SourceNone the normal case rather than an error.
type Peeker struct {
	Registry *harness.Registry
	Screen   fleet.ScreenFunc
	// Shown is the same tail as Screen with every cell the program drew faint
	// left blank, line for line. Agents draw placeholders and suggested next
	// prompts faint (Claude Code's "❯ commit this" after a turn), and only
	// Shown tells those apart from text a person typed. nil, or a reading
	// whose length differs from Screen's, reads the box from Screen alone, and
	// a faint suggestion then counts as a draft.
	Shown fleet.ScreenFunc
	Hook  HookFunc
	// Turn is the agent's hook-reported turn state, which [Peeker.Rest]
	// prefers to the screen's. nil means no hook state: Rest reads the screen
	// alone.
	Turn TurnFunc
}

// Peek reports what sess is blocked on and which answers are available.
//
// It never returns an error for "cannot tell": not being able to tell is a
// result (Source, Reason), not a failure. The error is reserved for being
// unable to look at all.
func (p *Peeker) Peek(ctx context.Context, sess fleet.Session) (Peek, error) {
	if p == nil || p.Registry == nil {
		return Peek{}, ErrNoRegistry
	}
	out := Peek{
		ID:        sess.ID,
		SessionID: sess.SessionID,
		Harness:   sess.Harness,
		State:     sess.State,
		Blocked:   sess.InInbox(),
		Rule:      -1,
		Source:    SourceNone,
	}

	tail, haveScreen := p.screen(ctx, sess)
	switch {
	case !haveScreen:
		p.fillNoScreen(&out, sess)
	case sess.Harness == "":
		out.Reason = "hv read the pane but no harness manifest identified the agent in it, so no rule can say what the screen means"
	default:
		p.fillFromScreen(&out, sess, tail)
	}
	out.Token = token(out)
	return out, nil
}

func (p *Peeker) screen(ctx context.Context, sess fleet.Session) ([]string, bool) {
	if p.Screen == nil {
		return nil, false
	}
	tail, ok := p.Screen(ctx, sess)
	if !ok || len(tail) == 0 {
		return nil, false
	}
	return tail, true
}

// noScreenReason is the honest statement of an impossibility, not a hedge: with
// no pane there is no screen, and every option and every answer in this package
// is read off a screen.
const noScreenReason = "hv owns no pane for this session, so there is no screen to read: blocked, reason unknown (hv only observes sessions other terminals own; a pane hv owns answers this)"

func (p *Peeker) fillNoScreen(out *Peek, sess fleet.Session) {
	out.Source = SourceNone
	if p.Hook != nil {
		if kind, text, ok := p.Hook(sess); ok {
			out.Source = SourceHook
			out.Kind = kind
			out.Prompt = text
			var b strings.Builder
			b.WriteString("the agent's own hook reported the block")
			if kind != "" {
				fmt.Fprintf(&b, " (%s)", kind)
			}
			if text != "" {
				b.WriteString(": " + text)
			}
			b.WriteString("; hv owns no pane for this session, so the screen cannot be read and no answer can be offered")
			out.Reason = b.String()
			return
		}
	}
	if sess.StateReason != "" {
		out.Reason = noScreenReason + " — the fleet source said: " + sess.StateReason
		return
	}
	out.Reason = noScreenReason
}

func (p *Peeker) fillFromScreen(out *Peek, sess fleet.Session, tail []string) {
	reg, id := p.Registry, sess.Harness
	out.Source = SourceScreen
	// Claude Code's @-mention menu is not a turn; read the screen as the fleet
	// does (fleet.MaskMentionMenu).
	tail = fleet.MaskMentionMenu(id, tail)

	state, rule, ok := reg.Classify(id, tail)
	if !ok {
		out.Reason = fmt.Sprintf("harness %s read the screen and no rule matched, so hv cannot say what the prompt is or how to answer it", id)
		return
	}
	out.Rule = rule
	out.State = mapState(state)
	out.Blocked = out.State == fleet.StateNeedsInput || out.State == fleet.StateLimitReached
	out.Kind = reg.RuleKind(id, rule)
	out.Prompt = reg.RulePrompt(id, rule, tail)
	out.Lines = ruleLines(reg, id, rule, tail)
	out.Reason = screenReason(reg, id, rule, state, tail)

	if !out.Blocked {
		return
	}
	out.Options = ParseOptions(out.Lines)
	out.Answers = offers(reg, id, rule, out.Options)
	if len(out.Answers) == 0 {
		out.Reason += " — the rule offers no answer, so this prompt can only be answered in the pane"
	}
	if n := untypeableOptions(out.Options); n > 0 {
		out.Reason += fmt.Sprintf(" — %d option(s) are numbered above %d and hv will not type a two-digit answer (a menu acts on the first digit), so they can only be picked in the pane", n, maxDigitOption)
	}
}

// ruleLines is the evidence: the rule's own region of the screen, or the inside
// of the dialog when the rule reads one, which is the only place a dialog's
// options are.
func ruleLines(reg *harness.Registry, id string, rule int, tail []string) []string {
	if reg.RuleShowsDialog(id, rule) {
		if inside, ok := reg.RuleDialog(id, rule, tail); ok {
			return inside
		}
	}
	return reg.RuleLines(id, rule, tail)
}

func screenReason(reg *harness.Registry, id string, rule int, state string, tail []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "harness %s screen rule %d reports %s", id, rule, state)
	if kind := reg.RuleKind(id, rule); kind != "" {
		fmt.Fprintf(&b, " (%s)", kind)
	}
	if msg := reg.RuleMessage(id, rule); msg != "" {
		b.WriteString(": " + msg)
	}
	if prompt := reg.RulePrompt(id, rule, tail); prompt != "" {
		b.WriteString(" — on screen: " + prompt)
	}
	if waits := reg.WaitsOn(id, tail); waits != "" {
		b.WriteString(" — waits on " + waits)
	}
	return b.String()
}

// offers turns a rule's [answers] block plus the options on the screen into the
// answers hv will send. Every branch is the manifest's decision, not hv's: an
// answer bound to an option is offered only while that option is on the screen,
// and a block that offers nothing yields nothing.
func offers(reg *harness.Registry, id string, rule int, opts []Option) []Offer {
	m := reg.Lookup(id)
	if m == nil || rule < 0 || rule >= len(m.Screen.Rule) {
		return nil
	}
	rl := &m.Screen.Rule[rule]
	ans := &rl.Answers
	if !ans.Any() {
		return nil
	}
	base := fmt.Sprintf("manifest %s screen rule %d", id, rule)
	out := make([]Offer, 0, 4+len(opts))

	for _, e := range []struct {
		action string
		ans    *harness.Answer
	}{
		{harness.ActionApprove, ans.Approve},
		{harness.ActionApproveAlways, ans.ApproveAlways},
		{harness.ActionDeny, ans.Deny},
	} {
		if e.ans == nil {
			continue
		}
		if o, ok := keyOffer(e.action, e.ans, opts, base); ok {
			out = append(out, o)
		}
	}

	if ans.Choose == harness.ChooseDigit {
		for _, o := range opts {
			keys, ok := digitKeys(o.Number)
			if !ok {
				continue
			}
			b, err := (&harness.Answer{Keys: keys}).KeyBytes()
			if err != nil {
				continue
			}
			out = append(out, Offer{
				Action: harness.ActionChoose,
				Label:  o.Label,
				Option: o.Number,
				Keys:   keys,
				Bytes:  b,
				Why:    fmt.Sprintf("%s answers.choose = %q, and option %d is on the screen", base, harness.ChooseDigit, o.Number),
			})
		}
	}

	if ans.Text {
		out = append(out, Offer{
			Action: harness.ActionText,
			Label:  "answer in words",
			Why:    base + " answers.text = true",
		})
	}
	return out
}

// untypeableOptions counts the options hv listed but will not type. See
// maxDigitOption: listing them and refusing them is honest, while typing them
// would send a different answer from the one the human read.
func untypeableOptions(opts []Option) int {
	n := 0
	for _, o := range opts {
		if _, ok := digitKeys(o.Number); !ok {
			n++
		}
	}
	return n
}

func keyOffer(action string, a *harness.Answer, opts []Option, base string) (Offer, bool) {
	// An option-bound answer types that option's number, and is offered only
	// while such an option is on the screen. This is the guard that keeps
	// approve_always from pressing 2 for "No" on a two-entry menu.
	if a.Option != "" {
		o, ok := matchOption(opts, a.Option)
		if !ok {
			return Offer{}, false
		}
		keys, ok := digitKeys(o.Number)
		if !ok {
			return Offer{}, false
		}
		b, err := (&harness.Answer{Keys: keys}).KeyBytes()
		if err != nil {
			return Offer{}, false
		}
		return Offer{
			Action: action,
			Label:  o.Label,
			Option: o.Number,
			Keys:   keys,
			Bytes:  b,
			Why:    fmt.Sprintf("%s answers.%s option = %q, matched by option %d %q", base, action, a.Option, o.Number, o.Label),
		}, true
	}
	if len(a.Keys) == 0 {
		return Offer{}, false
	}
	b, err := a.KeyBytes()
	if err != nil {
		return Offer{}, false
	}
	return Offer{
		Action: action,
		Label:  strings.Join(a.Keys, " "),
		Keys:   append([]string(nil), a.Keys...),
		Bytes:  b,
		Why:    fmt.Sprintf("%s answers.%s keys = %v", base, action, a.Keys),
	}, true
}

// mapState guards against a manifest naming a state hv has never heard of. The
// four live values are identical by design (see fleet.State), so this is not a
// translation.
func mapState(state string) fleet.State {
	switch fleet.State(state) {
	case fleet.StateWorking, fleet.StateIdle, fleet.StateNeedsInput, fleet.StateLimitReached, fleet.StateDone:
		return fleet.State(state)
	}
	return fleet.StateUnknown
}

// token digests everything an answer depends on: which agent, which rule, what
// the prompt says, which options are on the screen and what each offer would
// send. Two peeks of the same prompt have the same token; a redraw that changed
// the menu does not.
//
// It is a change detector, not a secret: it keeps hv from sending an answer
// against a screen that moved, which is a correctness property, and it is not
// an authentication token.
func token(p Peek) string {
	h := sha256.New()
	write := func(parts ...string) {
		for _, s := range parts {
			h.Write([]byte(s))
			h.Write([]byte{0})
		}
	}
	write("hv/respond/v1", p.ID, p.SessionID, p.Harness, string(p.Source), string(p.State), p.Kind, p.Prompt, fmt.Sprint(p.Rule), fmt.Sprint(p.Blocked))
	for _, o := range p.Options {
		write(fmt.Sprint(o.Number), o.Label)
	}
	for _, o := range p.Answers {
		write(o.Action, fmt.Sprint(o.Option), o.Label, strings.Join(o.Keys, "+"))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}
