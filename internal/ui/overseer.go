package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/overseer"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
)

// The overseer panel: `hv overseer`'s agent, floated over the Inbox.
//
// The overseer is an ordinary Claude Code chat in an hv pane (internal/overseer).
// Talking to it used to mean leaving the Inbox for its pane. The panel puts that
// pane on the right of the Inbox instead, so the list stays on screen and keeps
// updating while the user types to the overseer.
//
// What is in the panel is the REAL pane, not a chat UI: a second paneView, the
// same one the full pane view uses, pointed at the overseer's session and sized
// to the float (float.go). Keys, pastes and the mouse reach the overseer through
// that view's input.Dispatcher, so the panel has exactly one prefix key and the
// permanent paste gate like every other pane, and nothing here encodes a key or
// writes to the Manager. Nothing here changes what the overseer may do either:
// the rules on that (internal/overseer.Decide, cmd/hv's overseerMayTouch) are
// enforced in its tool calls, which this file never sees.
//
// Focus. While the panel has the keys, every key goes to the overseer except
// alt+0 and the prefix (ctrl+]), as in the full pane view. alt+0 or `ctrl+] w`
// gives the keys back to the Inbox and leaves the panel open; tab in the Inbox
// gives them to the panel again. ` in the Inbox, or `ctrl+] `` in the panel,
// closes it. Closing it never stops the overseer: it keeps running in the
// daemon, like any pane the Console is not showing.
//
// Size. The panel tells the daemon its size, as any view of a pane does, and
// the daemon lays the session out at the SMALLEST viewport of every attached
// client (session.Manager.Resize). So while the panel is open the overseer is
// at most the panel's size on every terminal, and when it closes this Console
// gives its viewport for the overseer back (ViewportReleaser): the session
// grows to the next-smallest client, or to its own base size when nobody else
// is attached, exactly as if this Console had never sized it. Holding a
// smaller size after the panel is gone would leave every other terminal
// showing the overseer in a panel-sized corner.

// overseerKey opens and closes the panel from the Inbox. A backtick: the quake
// console key, which no Inbox action uses, which is not a letter (so it cannot
// be mistaken for typing a name), and which `o` could not be, because `o` is
// the project picker.
const overseerKey = "`"

// overseerFloat is where the panel goes: the right 65% of the screen, between
// the header and the footer. Right rather than bottom because a chat wants
// rows more than columns, and because the Inbox's left columns are the ones
// that answer "who needs me?": the state glyph and the agent's name stay
// visible beside the panel, and so do the header and the footer with its
// counts and its WAITING badge. Below 64 columns the list's share would be too
// narrow to read and the panel takes the whole width; below 40 columns or 10
// rows there is no panel worth drawing and the key says so.
var overseerFloat = floatSpec{
	anchor: floatRight, pct: 65, top: 1, bottom: 1,
	keep: 24, minW: 40, minH: 8,
}

// overseerTick is the panel's repaint floor while it is on screen. Output
// wakes it sooner, through its own paneWatch.
const overseerTick = 100 * time.Millisecond

// overseerSyncEvery is how many ticks pass between re-reading the session.
const overseerSyncEvery = 10

// overseerSettle is how long after the panel closes output is not news: the
// overseer redraws itself at its new size when the panel gives the size back,
// and that redraw is not something the user has not seen.
const overseerSettle = 2 * time.Second

// ViewportReleaser is an optional session.Manager method: give one client's
// viewport for a session back without detaching from it. The overseer panel
// calls it when it closes. A Manager without it gets Resize with a zero size,
// which session.Mux takes to mean the same thing.
type ViewportReleaser interface {
	ReleaseViewport(ctx context.Context, id session.ID, client string) error
}

// overseerPanel is the panel's state. It hangs off model as one field.
type overseerPanel struct {
	open  bool // the user opened it and has not closed it
	focus bool // the keyboard is on the panel rather than the Inbox

	// pv is the panel's pane view, made the first time an overseer is seen
	// (or the panel is opened) and kept: its watch is also how the Inbox
	// learns that a hidden overseer printed something.
	pv *paneView

	// sent is the size this Console last reported for sentFor; zero means it
	// holds no viewport for the overseer, so closing has nothing to give back.
	sent    [2]int
	sentFor session.ID

	ticks    int
	ticking  bool
	hiddenAt time.Time
	unread   bool

	starting bool
	note     string // why there is no overseer to show, when that is known
	mode     overseer.Mode
	// freshAt is when the panel started an overseer: until the session list
	// is re-read the panel's own view is the only place it is known.
	freshAt time.Time
}

type overseerTickMsg struct{}

// overseerStartedMsg reports Options.StartOverseer.
type overseerStartedMsg struct {
	id  session.ID
	err error
}

// overseerSizedMsg reports a resize or a release of the overseer's size.
type overseerSizedMsg struct {
	verb string
	err  error
}

// overseerSession is the overseer's session: a running one if there is one,
// else one whose overseer exited, so the panel can say why and offer `r`.
func (m *model) overseerSession() (session.Info, bool) {
	var dead session.Info
	found := false
	for _, in := range m.sessions {
		if len(in.Panes) == 0 || !overseer.Is(in.Panes[0].Command) {
			continue
		}
		if !in.Panes[0].Exited {
			return in, true
		}
		if !found {
			dead, found = in, true
		}
	}
	if found {
		return dead, true
	}
	// Just started, and the session list has not been re-read since.
	if pv := m.ov.pv; pv != nil && pv.sid != "" && time.Since(m.ov.freshAt) < 5*time.Second && len(pv.info.Panes) > 0 && overseer.Is(pv.info.Panes[0].Command) {
		return pv.info, true
	}
	return session.Info{}, false
}

// overseerRect is where the panel is drawn now, and whether it is.
func (m *model) overseerRect() (pane.Region, bool) {
	if !m.ov.open || m.panes == nil {
		return pane.Region{}, false
	}
	switch m.mode {
	case modeList, modeFilter, modePrompt, modeAnswer:
	default:
		// Help, settings, the project picker and the pane view own the screen.
		return pane.Region{}, false
	}
	return overseerFloat.place(m.width, m.height)
}

// overseerHasKeys reports whether the next key belongs to the panel.
func (m *model) overseerHasKeys() bool {
	if !m.ov.focus || m.mode != modeList {
		return false
	}
	_, ok := m.overseerRect()
	return ok
}

// newOverseerView makes the panel's pane view.
func (m *model) newOverseerView() *paneView {
	pv := newPaneView(m.panes.mgr, m.panes.client)
	pv.harnessForPID = m.panes.harnessForPID
	pv.float = true
	if pv.watch != nil {
		pv.watch.float = true
	}
	return pv
}

// toggleOverseer is ` in the Inbox.
func (m *model) toggleOverseer() tea.Cmd {
	if m.ov.open {
		return m.closeOverseer()
	}
	return m.openOverseer()
}

func (m *model) openOverseer() tea.Cmd {
	if !m.ownsPanes() {
		m.status = "the overseer panel needs the hv daemon, and this Console has none"
		return nil
	}
	m.ov.open = true
	if _, ok := m.overseerRect(); !ok {
		m.ov.open = false
		needW, needH := overseerFloat.minW, overseerFloat.minH+overseerFloat.top+overseerFloat.bottom
		m.status = fmt.Sprintf("too small for the overseer panel: need %dx%d, have %dx%d (enter on its row opens it full screen)",
			needW, needH, m.width, m.height)
		// In a window this small the footer has about 19 cells for it, and
		// the long line was cut before the size it needs (#109).
		m.statusShort = statusFit{long: m.status, short: fmt.Sprintf("panel needs %dx%d", needW, needH)}
		return nil
	}
	cfg, _ := config.LoadFile()
	m.ov.mode, _ = overseer.Parse(cfg.OverseerMode)
	m.ov.unread = false
	m.ov.hiddenAt = time.Time{}
	m.ov.note = ""
	if m.ov.pv == nil {
		m.ov.pv = m.newOverseerView()
	}
	if in, ok := m.overseerSession(); ok {
		m.ov.pv.open(in.ID)
		m.ov.pv.sync(context.Background())
	}
	m.ov.pv.full = true
	m.focusOverseer(true)
	return nil // overseerKeep sizes it and starts its clock
}

func (m *model) closeOverseer() tea.Cmd {
	m.ov.open, m.ov.focus = false, false
	m.ov.hiddenAt = time.Now()
	var cmds []tea.Cmd
	if pv := m.ov.pv; pv != nil {
		// A half-typed prefix must not be waiting for the next time.
		pv.disp.SetMode(input.ModePassthrough)
		pv.copy, pv.help = nil, false
		if m.ov.sent != [2]int{} && m.ov.sentFor != "" {
			cmds = append(cmds, m.releaseOverseerCmd(m.ov.sentFor))
		}
		cmds = append(cmds, pv.watch.waitCmd())
	}
	m.ov.sent, m.ov.sentFor = [2]int{}, ""
	return tea.Batch(cmds...)
}

// focusOverseer moves the keyboard to the panel (true) or the Inbox (false).
func (m *model) focusOverseer(on bool) {
	m.ov.focus = on
	if pv := m.ov.pv; pv != nil {
		if pv.blurred == on {
			pv.blurred = !on
			pv.full = true
		}
		if !on {
			pv.disp.SetMode(input.ModePassthrough)
		}
	}
}

// overseerCaption is the panel's top border: what it is, its mode, and the
// keys that leave it, because a panel that takes every key has to say on its
// face how to get the keys back.
func (m *model) overseerCaption() string {
	pre := ""
	if m.ov.pv != nil {
		pre = m.ov.pv.keymap.Prefix.Pretty() + " "
	}
	if m.ov.focus {
		return "overseer · alt+0 or " + pre + "w: list · " + pre + "` closes · " + string(m.ov.mode)
	}
	return "overseer · tab types here · ` closes · " + string(m.ov.mode)
}

// overseerPanelKeys is the panel's own keys, for both `?` screens: the
// Inbox's, and the panel's own (helpview.go). The handler is overseerKeyPress.
func overseerPanelKeys(prefix string) []helpRow {
	return []helpRow{
		{Keys: "alt+0", Desc: "keys back to the list; the panel stays"},
		{Keys: prefix + " w", Desc: "the same"},
		{Keys: prefix + " `", Desc: "close it; the overseer keeps running"},
		{Keys: "click", Desc: "in it: it takes the keys; out: the list"},
	}
}

// overseerKeyPress routes one key press while the panel has the keyboard.
func (m *model) overseerKeyPress(k tea.KeyPressMsg) tea.Cmd {
	key := k.String()
	pv := m.ov.pv
	if key == "alt+0" {
		m.focusOverseer(false)
		return nil
	}
	if pv == nil || pv.sid == "" {
		// Nothing to type into: the panel is the offer to start one.
		switch key {
		case "enter":
			return m.startOverseerCmd()
		case overseerKey, "esc":
			return m.closeOverseer()
		case "tab":
			m.focusOverseer(false)
		}
		return nil
	}
	if pv.mode() == input.ModeCommand && key == overseerKey {
		return m.closeOverseer()
	}
	act, cmd := pv.key(k)
	switch act {
	case paneConsole:
		m.focusOverseer(false)
	case paneGrid, paneProjects:
		pv.status = "not in the overseer panel: alt+0 for the list first"
		pv.scr.dirty = true
	}
	return cmd
}

// overseerMouse routes the mouse while the panel is drawn. It reports whether
// the event was the panel's; an event outside it goes on to the Inbox.
func (m *model) overseerMouse(msg tea.MouseMsg) (tea.Cmd, bool) {
	r, ok := m.overseerRect()
	if !ok || m.mode != modeList {
		return nil, false
	}
	mo := msg.Mouse()
	_, press := msg.(tea.MouseClickMsg)
	inside := mo.X >= r.X && mo.Y >= r.Y && mo.X < r.X+r.Width && mo.Y < r.Y+r.Height
	if !inside {
		if press && m.ov.focus {
			m.focusOverseer(false)
		}
		return nil, false
	}
	if press && !m.ov.focus {
		m.focusOverseer(true)
	}
	pv := m.ov.pv
	if pv == nil || pv.sid == "" {
		return nil, true
	}
	_, cmd := pv.mouse(shiftMouse(msg, r.X, r.Y))
	return cmd, true
}

// shiftMouse moves a mouse event into a float's own coordinates.
func shiftMouse(msg tea.MouseMsg, dx, dy int) tea.MouseMsg {
	switch v := msg.(type) {
	case tea.MouseClickMsg:
		v.X, v.Y = v.X-dx, v.Y-dy
		return v
	case tea.MouseReleaseMsg:
		v.X, v.Y = v.X-dx, v.Y-dy
		return v
	case tea.MouseWheelMsg:
		v.X, v.Y = v.X-dx, v.Y-dy
		return v
	case tea.MouseMotionMsg:
		v.X, v.Y = v.X-dx, v.Y-dy
		return v
	}
	return msg
}

// overseerUpdate handles what belongs to the panel. done says the message was
// the panel's alone and the rest of Update must not see it.
func (m *model) overseerUpdate(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if m.overseerHasKeys() && !m.attaching {
			return m.overseerKeyPress(msg), true
		}
	case tea.PasteMsg:
		if m.overseerHasKeys() {
			if pv := m.ov.pv; pv != nil && pv.sid != "" {
				// The permanent gate: one paste, one Dispatcher.PasteText call.
				_, cmd := pv.paste(msg.Content)
				return cmd, true
			}
			return nil, true
		}
	case tea.MouseMsg:
		if m.mode == modeList {
			return m.overseerMouse(msg)
		}
	case paneWakeMsg:
		if msg.float {
			return m.overseerWake(), true
		}
	case overseerTickMsg:
		return m.overseerTicked(), true
	case overseerStartedMsg:
		return m.overseerStarted(msg), true
	case overseerSizedMsg:
		if msg.err != nil && m.ov.pv != nil {
			m.ov.pv.status = msg.verb + " failed: " + msg.err.Error()
			m.ov.pv.scr.dirty = true
		}
		return nil, true
	}
	return nil, false
}

// overseerWake is output from the overseer.
func (m *model) overseerWake() tea.Cmd {
	pv := m.ov.pv
	if pv == nil {
		return nil
	}
	if _, shown := m.overseerRect(); shown {
		return pv.watch.waitCmd() // the frame is drawn by the render that follows
	}
	if m.ov.open {
		// Open but not drawable right now (the pane view or help is up): the
		// clock restarts when it is drawn again.
		return nil
	}
	pv.watch.frame() // drained: the next showing is a full repaint anyway
	if time.Since(m.ov.hiddenAt) < overseerSettle {
		return pv.watch.waitCmd()
	}
	// News. Stop listening until the user has looked: one marker is enough.
	m.ov.unread = true
	return nil
}

func (m *model) overseerTicked() tea.Cmd {
	if _, shown := m.overseerRect(); !shown || m.ov.pv == nil {
		m.ov.ticking = false
		return nil
	}
	m.ov.ticks++
	if m.ov.ticks%overseerSyncEvery == 0 && m.ov.pv.sid != "" {
		m.ov.pv.sync(context.Background())
	}
	return tea.Batch(tea.Tick(overseerTick, func(time.Time) tea.Msg { return overseerTickMsg{} }), m.ov.pv.watch.waitCmd())
}

// overseerKeep runs after every Update: it points the panel at the overseer,
// sizes it to the float, and keeps its clock going while it is on screen.
func (m *model) overseerKeep() tea.Cmd {
	if m.panes == nil || m.panes.mgr == nil {
		return nil
	}
	f := &m.ov
	in, have := m.overseerSession()
	if f.pv == nil {
		if !have {
			return nil
		}
		// An overseer exists, so listen to it even with the panel shut: that
		// is how the Inbox can say it has news.
		f.pv = m.newOverseerView()
		f.pv.blurred = true
		f.pv.open(in.ID)
		f.pv.sync(context.Background())
		f.hiddenAt = time.Now()
		if !f.open {
			return f.pv.watch.waitCmd()
		}
	}
	pv := f.pv
	if m.mode == modePanes && m.panes.sid != "" && m.panes.sid == f.sentFor {
		// The full pane view is on the overseer and has told the daemon its
		// own size, on the same connection. The panel's size is no longer
		// held; it is sent again when the panel is next drawn.
		f.sent, f.sentFor = [2]int{}, ""
	}
	if have && pv.sid != in.ID {
		pv.open(in.ID)
		pv.sync(context.Background())
	} else if !have && pv.sid != "" {
		// Gone (closed, killed). The panel offers to start another.
		pv.open("")
	}
	if !f.open {
		return nil
	}
	r, shown := m.overseerRect()
	if !shown {
		if f.focus && m.mode == modeList {
			// Too small to draw: an invisible panel must not keep the keys.
			m.focusOverseer(false)
		}
		return nil
	}
	pv.setSize(r.Width, r.Height+overseerStatusRow)
	if c := m.overseerCaption(); c != pv.caption {
		pv.caption = c
		pv.full = true
	}
	var cmds []tea.Cmd
	if !f.ticking {
		f.ticking = true
		cmds = append(cmds, tea.Tick(overseerTick, func(time.Time) tea.Msg { return overseerTickMsg{} }), pv.watch.waitCmd())
	}
	if pv.sid != "" {
		cols, rows := pv.drawSize(r.Width, r.Height)
		if f.sent != [2]int{cols, rows} || f.sentFor != pv.sid {
			f.sent, f.sentFor = [2]int{cols, rows}, pv.sid
			cmds = append(cmds, m.sizeOverseerCmd(pv.sid, cols, rows))
		}
	}
	return tea.Batch(cmds...)
}

func (m *model) sizeOverseerCmd(id session.ID, cols, rows int) tea.Cmd {
	mgr, client := m.panes.mgr, m.panes.client
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = overseerSizedMsg{verb: "resize", err: fmt.Errorf("resize unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return overseerSizedMsg{verb: "resize", err: mgr.Resize(ctx, id, client, cols, rows)}
	}
}

// releaseOverseerCmd gives this Console's viewport for the overseer back. See
// the file comment for why that, and not a resize to some remembered size, is
// what restores the overseer for every other client.
func (m *model) releaseOverseerCmd(id session.ID) tea.Cmd {
	mgr, client := m.panes.mgr, m.panes.client
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = overseerSizedMsg{verb: "release", err: fmt.Errorf("release unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if rel, ok := mgr.(ViewportReleaser); ok {
			return overseerSizedMsg{verb: "release", err: rel.ReleaseViewport(ctx, id, client)}
		}
		return overseerSizedMsg{verb: "release", err: mgr.Resize(ctx, id, client, 0, 0)}
	}
}

// startOverseerCmd starts an overseer the way `hv overseer` does, at the
// panel's size. It is only ever the answer to a key the panel offered.
func (m *model) startOverseerCmd() tea.Cmd {
	if m.ov.starting {
		return nil
	}
	if m.startOverseer == nil {
		m.ov.note = "this Console cannot start one: run `hv overseer -d` in a shell"
		return nil
	}
	r, _ := m.overseerRect()
	cols, rows := max(1, r.Width-2), max(1, r.Height-3)
	start := m.startOverseer
	m.ov.starting, m.ov.note = true, ""
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = overseerStartedMsg{err: fmt.Errorf("start unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		id, err := start(ctx, cols, rows)
		return overseerStartedMsg{id: id, err: err}
	}
}

func (m *model) overseerStarted(msg overseerStartedMsg) tea.Cmd {
	m.ov.starting = false
	if msg.err != nil {
		m.ov.note = "could not start it: " + startFailure(msg.err)
		return nil
	}
	if msg.id == "" {
		m.ov.note = "could not start it: no session id came back"
		return nil
	}
	if m.ov.pv == nil {
		m.ov.pv = m.newOverseerView()
	}
	m.ov.pv.open(msg.id)
	m.ov.freshAt = time.Now()
	m.ov.pv.blurred = !m.ov.focus
	m.ov.pv.sync(context.Background())
	m.owned[string(msg.id)] = msg.id
	return m.ownersCmd()
}

// overseerStatusRow is the pane view's own status line, which the panel does
// not draw. A paneView's last row is its status line; in the panel that row
// sat under the panel's bottom border, outside the box, as a stray line above
// the Console's footer (v0.4.0 playtest). The panel's view is sized one row
// taller than the panel, so its frame fills the whole box, its status row is
// dropped, and overseerFooter says the same things in the Console's real
// status line.
const overseerStatusRow = 1

// renderOverseer draws the panel into r.
func (m *model) renderOverseer(r pane.Region) string {
	pv := m.ov.pv
	if pv != nil && pv.sid != "" {
		pv.setSize(r.Width, r.Height+overseerStatusRow)
		if out := pv.render(); out != "" {
			rows := strings.Split(out, "\n")
			if len(rows) > r.Height {
				rows = rows[:r.Height]
			}
			return strings.Join(rows, "\n")
		}
	}
	return m.renderNoOverseer(r)
}

// overseerFooter is what the panel's own status line would say, for the
// Console's footer: where the keys go while the panel has them, and any note,
// message or error the panel's view has. ok is false while the keys are on
// the list (the panel's caption says "tab types here" then), and the footer
// says its usual things.
func (m *model) overseerFooter() (string, lipgloss.Style, bool) {
	pv := m.ov.pv
	if pv == nil || pv.sid == "" || !m.ov.focus {
		return "", styDim, false
	}
	if _, shown := m.overseerRect(); !shown {
		return "", styDim, false
	}
	var bits []string
	if s, ok := pv.slot(pv.focused()); ok && s.info.Exited {
		bits = append(bits, pv.exitBit(s.info, m.width/2))
	}
	if pv.note != "" {
		bits = append(bits, pv.note)
	}
	if pv.status != "" {
		bits = append(bits, pv.status)
	}
	if pv.err != nil {
		bits = append(bits, "hv: "+pv.err.Error())
	}
	bits = append(bits, pv.modeWords())
	style := styDim
	switch pv.mode() {
	case input.ModeCommand:
		style = styBand
	case input.ModeCopy:
		style = styBlocked
	}
	return strings.Join(bits, " · "), style, true
}

func (m *model) ovFooterOK() bool {
	_, _, ok := m.overseerFooter()
	return ok
}

// renderNoOverseer is the panel with no overseer in it: the offer to start
// one, in the mode it would start in, and never a start without the key.
func (m *model) renderNoOverseer(r pane.Region) string {
	mode := m.ov.mode
	if mode == "" {
		mode = overseer.Default
	}
	body := []string{"no overseer is running"}
	switch {
	case m.ov.starting:
		body = append(body, "", "starting one in "+string(mode)+" mode...")
	default:
		body = append(body, "",
			"enter starts one in "+string(mode)+" mode:",
			mode.Describe()+".",
			"",
			"it acts only on agents it starts itself; yours it only looks at.",
			"change the mode with , (settings) or `hv overseer mode`.",
		)
		if m.ov.note != "" {
			body = append(body, "", m.ov.note)
		}
	}
	title := "overseer · enter starts it · ` closes"
	if !m.ov.focus {
		title = "overseer · tab types here · ` closes"
	}
	return boxFrame(r.Width, r.Height, title, body, m.ov.focus)
}

// boxFrame is a bordered box of exactly w x h cells with a title in its top
// edge and plain lines inside, each wrapped to fit. Heavy lines when focused,
// light ones when not, so focus survives NO_COLOR (view.go's rule).
func boxFrame(w, h int, title string, body []string, focused bool) string {
	if w < 4 || h < 3 {
		return lines(nil, h)
	}
	g, st := lightBox, styDim
	if focused {
		g, st = heavyBox, styTitle
	}
	inner := w - 2
	top := g.tl + g.h + " " + truncate(title, max(0, inner-3)) + " "
	top = truncate(top, w-1)
	top += strings.Repeat(g.h, max(0, w-1-displayWidth(top))) + g.tr
	out := []string{st.Render(top)}
	var text []string
	for _, b := range body {
		text = append(text, wrapPlain(b, inner-2)...)
	}
	for i := 0; i < h-2; i++ {
		l := ""
		if i < len(text) {
			l = text[i]
		}
		cell := " " + padRight(truncate(l, inner-2), inner-2) + " "
		ls := styText
		if i > 0 {
			ls = styDim
		}
		out = append(out, st.Render(g.v)+ls.Render(cell)+st.Render(g.v))
	}
	out = append(out, st.Render(g.bl+strings.Repeat(g.h, inner)+g.br))
	return strings.Join(out, "\n")
}

// overseerHint is the Inbox header's marker for a panel that is not on screen:
// the overseer is waiting on the user, or has printed something since the
// panel was closed. Plain text plus its style; colour is never the only
// carrier, so each says it in words and starts with its own glyph.
func (m *model) overseerHint() (string, lipgloss.Style) {
	if _, shown := m.overseerRect(); shown || m.panes == nil {
		return "", styDim
	}
	if _, have := m.overseerSession(); !have {
		return "", styDim
	}
	for _, it := range m.items {
		if it.Bucket == rank.BucketBlocked && m.isOverseer(it.Session) {
			return "! overseer is waiting on you · ` opens it", styBlocked
		}
	}
	if m.ov.unread {
		return "● overseer has new output · ` opens it", styTitle
	}
	return "", styDim
}
