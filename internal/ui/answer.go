package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"tuios.dev/harness"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/respond"
	"github.com/Dukotah/hv/internal/session"
)

// Answering a waiting agent from the Inbox (`p`, then the option's number).
//
// The prompt is read off the screen by internal/respond, the same code
// `hv send -force <agent> 1` uses, and the answer is the key the harness
// manifest names for that option. Nothing here parses a menu or picks a key.
//
// The key is `p` and then a digit, not a digit alone, because 1-9 already jump
// to a row and alt+1-9 already open a tab. Overloading either would let a
// keystroke meant to move the cursor answer an approval prompt. The second key
// is also the confirmation: the footer names the agent being answered before
// anything is typed into it.
//
// Three rules hold throughout, and each is a refusal with a status line rather
// than a fallback:
//
//   - Only an agent in a pane hv owns is answered. There is no screen to read
//     for any other, and no input path into it.
//   - The answer carries the token of the reading the detail pane showed, and
//     respond.Responder re-reads the screen before typing (RequireToken). A
//     prompt that changed in between is refused as stale, not answered blind.
//   - At most once. A failed or half-sent answer is reported and never
//     retried: a repeated digit can answer the NEXT prompt, which nobody read.

// answerTimeout bounds one read of a prompt, or one answer to it. The Manager
// call behind it is a snapshot or a queued key, both well under this.
const answerTimeout = 5 * time.Second

// answerPeek is what hv read off one waiting agent's screen. It is both the
// detail pane's list of options and, once `p` is pressed, the reading the
// answer is checked against.
type answerPeek struct {
	id   string        // the Inbox row, which is what the focus pin holds
	name string        // the row's label, for the status line
	sess fleet.Session // as the scan reported it: Harness picks the manifest
	sid  session.ID
	pane session.PaneID
	peek respond.Peek
	err  error // the screen could not be looked at at all
}

// peekMsg is a finished read of a waiting agent's prompt.
type peekMsg answerPeek

// answeredMsg reports one answer. wrote says whether any key reached the
// pane's input path, which is the difference between "nothing was typed" and
// "it may have arrived".
type answeredMsg struct {
	name   string
	option int
	label  string
	wrote  bool
	err    error
}

// reg is the harness registry prompts are read with: the bundled manifests,
// which are also what the fleet scan classified the row with.
func (m *model) reg() *harness.Registry {
	if m.registry != nil {
		return m.registry
	}
	return agents.Registry()
}

// agentPane is the pane a fleet row's agent runs in, when hv owns one. The pid
// is the join, as it is for the scan that read the row's state (cmd/hv's
// paneScreen): a pane's child process IS the agent the scan found. A session
// with a single live pane needs no pid to say which one it is.
func (m *model) agentPane(s fleet.Session) (session.ID, session.PaneID, bool) {
	if !m.ownsPanes() {
		return "", "", false
	}
	sid, ok := m.ownedSession(s)
	if !ok {
		return "", "", false
	}
	for _, in := range m.sessions {
		if in.ID != sid {
			continue
		}
		var live []session.PaneInfo
		for _, p := range in.Panes {
			if p.Exited {
				continue
			}
			if s.PID > 0 && p.Pid == s.PID {
				return sid, p.ID, true
			}
			live = append(live, p)
		}
		if len(live) == 1 {
			return sid, live[0].ID, true
		}
	}
	return "", "", false
}

// paneLines reads a pane's screen as the harness rules expect it: plain text,
// bottom line last, the blank rows under the last output dropped.
func paneLines(ctx context.Context, mgr session.Manager, sid session.ID, p session.PaneID) ([]string, bool) {
	raw, err := mgr.Snapshot(ctx, sid, p, 0)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	snap, err := pane.DecodeSnapshot(raw)
	if err != nil {
		return nil, false
	}
	lines := pane.SnapshotText(snap)
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, len(lines) > 0
}

// peeker reads one pane, fresh on every call: Responder calls it again just
// before typing, and that second read is what catches a prompt that moved.
func peeker(reg *harness.Registry, mgr session.Manager, sid session.ID, p session.PaneID) *respond.Peeker {
	return &respond.Peeker{
		Registry: reg,
		Screen: func(ctx context.Context, _ fleet.Session) ([]string, bool) {
			return paneLines(ctx, mgr, sid, p)
		},
	}
}

// peekCmd reads the prompt of the focused row when it is an agent waiting on
// the user in a pane hv owns. Any other row has nothing to list, and clears
// what was listed before.
func (m *model) peekCmd(it rank.Item) tea.Cmd {
	if m.peek != nil && m.peek.id != it.Session.ID {
		m.peek = nil
	}
	if it.Bucket != rank.BucketBlocked {
		m.peek = nil
		return nil
	}
	sid, p, ok := m.agentPane(it.Session)
	if !ok {
		m.peek = nil
		return nil
	}
	base := answerPeek{id: it.Session.ID, name: m.label(it.Session), sess: it.Session, sid: sid, pane: p}
	mgr, reg := m.panes.mgr, m.reg()
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				out := base
				out.err = fmt.Errorf("prompt unreadable: %v", r)
				msg = peekMsg(out)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), answerTimeout)
		defer cancel()
		out := base
		out.peek, out.err = peeker(reg, mgr, sid, p).Peek(ctx, base.sess)
		return peekMsg(out)
	}
}

// applyPeek keeps a reading only while its row still has the focus: a late
// reply for a row the user has moved off would list another agent's options.
func (m *model) applyPeek(msg peekMsg) {
	it, ok := focusedItem(m.visible(), m.focusID)
	if !ok || it.Session.ID != msg.id || it.Bucket != rank.BucketBlocked {
		return
	}
	p := answerPeek(msg)
	m.peek = &p
}

// choices is the options hv will type for a reading: the ones the manifest's
// [answers] block offers as a digit. A listed option that is not among them
// (two digits, or a rule that answers no menu) is picked in the pane.
func choices(p respond.Peek) []respond.Offer {
	var out []respond.Offer
	for _, o := range p.Answers {
		if o.Action == harness.ActionChoose {
			out = append(out, o)
		}
	}
	return out
}

// startAnswer is `p`. It types nothing: it checks that there is something hv
// may answer and, if there is, asks for the option's number in the footer.
func (m *model) startAnswer(items []rank.Item) tea.Cmd {
	it, ok := focusedItem(items, m.focusID)
	if !ok {
		return nil
	}
	s := it.Session
	name := m.label(s)
	if it.Bucket != rank.BucketBlocked {
		m.status = name + " is not waiting on you: there is nothing to answer"
		return nil
	}
	if _, _, ok := m.agentPane(s); !ok {
		m.status = name + " is not in an hv pane, so hv cannot type into it: answer it where it runs"
		return nil
	}
	p := m.peek
	if p == nil || p.id != s.ID {
		m.status = "still reading " + name + "'s prompt: press p again in a moment"
		return m.peekCmd(it)
	}
	if p.err != nil {
		m.status = "cannot read " + name + "'s prompt: " + p.err.Error()
		return nil
	}
	if len(choices(p.peek)) == 0 {
		m.status = "hv could not read options it can type on " + name + "'s prompt, so it types nothing: press enter to answer it there"
		return nil
	}
	a := *p
	m.answer = &a
	m.mode = modeAnswer
	return nil
}

// answerPrompt is the footer while an answer is being picked.
func (m *model) answerPrompt() string {
	if m.answer == nil {
		return ""
	}
	cs := choices(m.answer.peek)
	keys := fmt.Sprint(cs[0].Option)
	if len(cs) > 1 {
		keys += "-" + fmt.Sprint(cs[len(cs)-1].Option)
	}
	return "answer " + m.answer.name + ": press " + keys + " · esc cancels"
}

// answerKey is the key pressed after `p`. Only a digit the reading offers is
// typed; any other key leaves the agent alone and says so.
func (m *model) answerKey(cmd keyCmd) tea.Cmd {
	a := m.answer
	m.mode, m.answer = modeList, nil
	if cmd.Action == actQuit {
		return tea.Quit
	}
	if a == nil {
		return nil
	}
	if cmd.Action != actPick {
		m.status = "did not answer " + a.name + ": nothing was typed"
		return nil
	}
	n := cmd.Mark
	offer, ok := a.peek.Offer(harness.ActionChoose, n)
	if !ok {
		m.status = fmt.Sprintf("%s's prompt does not offer option %d: nothing was typed", a.name, n)
		return nil
	}
	m.status = fmt.Sprintf("answering %s with %d (%s)...", a.name, n, offer.Label)
	return answerCmd(m.panes.mgr, m.reg(), *a, n, offer.Label)
}

// answerTypist is the pane's input path, noting whether anything was sent.
type answerTypist struct {
	be    pane.PaneBackend
	wrote bool
}

func (t *answerTypist) SendKey(k pane.KeyEvent) error {
	t.wrote = true
	return t.be.SendKey(k)
}

func (t *answerTypist) Paste(b []byte) error {
	t.wrote = true
	return t.be.Paste(b)
}

// answerCmd types option n into the agent a was read from, once. Responder
// re-reads the screen first and refuses unless it is still the prompt the
// user was shown; the backend is asked for only after every check passed.
func answerCmd(mgr session.Manager, reg *harness.Registry, a answerPeek, n int, label string) tea.Cmd {
	return func() (msg tea.Msg) {
		t := &answerTypist{}
		defer func() {
			if r := recover(); r != nil {
				msg = answeredMsg{name: a.name, option: n, label: label, wrote: t.wrote, err: fmt.Errorf("answer unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), answerTimeout)
		defer cancel()
		rs := &respond.Responder{
			Peeker:       peeker(reg, mgr, a.sid, a.pane),
			RequireToken: true,
			Pane: func(fleet.Session) (respond.Typist, bool) {
				be, ok := mgr.Backend(a.sid, a.pane)
				if !ok || be == nil {
					return nil, false
				}
				t.be = be
				return t, true
			},
		}
		_, err := rs.Respond(ctx, a.sess, respond.Choice{Action: harness.ActionChoose, Option: n, Token: a.peek.Token})
		return answeredMsg{name: a.name, option: n, label: label, wrote: t.wrote, err: err}
	}
}

// applyAnswered says what became of an answer. A failure after a key was sent
// is reported as possibly delivered and is not sent again.
func (m *model) applyAnswered(msg answeredMsg) tea.Cmd {
	switch {
	case msg.err == nil:
		m.status = fmt.Sprintf("answered %s: %d (%s)", msg.name, msg.option, msg.label)
	case msg.wrote:
		m.status = fmt.Sprintf("answering %s failed part-way, so %d may have arrived; not sent again: %v", msg.name, msg.option, msg.err)
	case errors.Is(msg.err, respond.ErrStale):
		m.status = msg.name + "'s prompt changed since it was read: nothing was typed, look again"
	case errors.Is(msg.err, respond.ErrNotBlocked):
		m.status = msg.name + " is no longer waiting on you: nothing was typed"
	case errors.Is(msg.err, respond.ErrNoPane):
		m.status = msg.name + " has no pane hv can type into: nothing was typed"
	default:
		m.status = fmt.Sprintf("did not answer %s: %v; nothing was typed", msg.name, msg.err)
	}
	m.peek = nil
	return m.scanCmd()
}

// answerLines is the detail pane's account of a waiting agent's prompt: what
// it asks and the options hv read, or why there are none to pick here.
func (m *model) answerLines(it rank.Item, width int) []string {
	p := m.peek
	if p == nil || p.id != it.Session.ID || it.Bucket != rank.BucketBlocked {
		return nil
	}
	var out []string
	if p.err != nil {
		return append(wrapStyled("could not read the prompt: "+p.err.Error(), width, styErr), "")
	}
	if p.peek.Prompt != "" {
		out = append(out, wrapStyled(p.peek.Prompt, width, styTitle)...)
	}
	typeable := map[int]bool{}
	for _, o := range choices(p.peek) {
		typeable[o.Option] = true
	}
	for _, o := range p.peek.Options {
		l := fmt.Sprintf("  %d. %s", o.Number, o.Label)
		if !typeable[o.Number] {
			l += " (pick it in the pane)"
		}
		out = append(out, styText.Render(truncate(l, width)))
	}
	if len(typeable) > 0 {
		out = append(out, styDim.Render(truncate("p, then a number, answers it from here", width)))
	} else {
		out = append(out, wrapStyled("hv read no options it can type here: press enter to answer it in its pane", width, styDim)...)
	}
	return append(out, "")
}

// wrapStyled wraps plain text and styles each line after it is cut (roadmap
// note 1f).
func wrapStyled(s string, width int, st lipgloss.Style) []string {
	ls := wrapPlain(s, width)
	for i := range ls {
		ls[i] = st.Render(ls[i])
	}
	return ls
}
