package ui

import (
	"fmt"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Dukotah/hv/internal/hv/input"
	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/rank"
	"github.com/Dukotah/hv/internal/hv/session"
)

// Getting around without the prefix.
//
// The prefix key is the right default for a multiplexer — it is the only way to
// be sure a keystroke the agent needs is never taken — and it is also why
// moving between agents felt like more work than clicking terminal tabs. Three
// things fix that without taking a single ordinary key away from the agent:
//
//   - The pane view's bottom row is a tab strip: the agent list, every agent hv
//     is running (numbered, with its state), and "+". All of it is clickable.
//   - alt+1..9 jumps to that tab, alt+0 is the agent list, and ctrl+pgup /
//     ctrl+pgdown step through the tabs, the way they do in a browser.
//   - In the Console the mouse works: click a row to select it, click it again
//     to open it, wheel to move.
//
// The direct keys are chords no agent TUI binds. Plain arrows, enter, esc and
// every letter still go to the agent untouched.

type tabKind uint8

const (
	tabConsole tabKind = iota
	tabSession
	tabNew
	tabGrid
)

// paneTab is one agent in the tab strip.
type paneTab struct {
	sid    session.ID
	name   string
	bucket rank.Bucket
}

type tabHit struct {
	x0, x1 int
	kind   tabKind
	sid    session.ID
}

// tabNameMax keeps one long directory name from eating the strip.
const tabNameMax = 16

// setSessions records the daemon's sessions in a stable order, so a tab keeps
// its number for as long as its agent lives.
func (m *model) setSessions(list []session.Info) {
	m.sessions = sortedSessions(list)
}

// sortedSessions is the one order agents are shown in: oldest first, so a tab
// keeps its number for as long as the agent lives. The grid uses it too, which
// is what makes tile 2 and tab 2 the same agent.
func sortedSessions(list []session.Info) []session.Info {
	out := append([]session.Info(nil), list...)
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// buildTabs is the strip's contents: every hv session, with the state the
// fleet scan last saw for it.
func (m *model) buildTabs() []paneTab {
	state := map[session.ID]rank.Bucket{}
	for _, it := range m.items {
		if sid, ok := m.ownedSession(it.Session); ok {
			state[sid] = it.Bucket
		}
	}
	out := make([]paneTab, 0, len(m.sessions))
	for _, s := range m.sessions {
		name := s.Name
		if name == "" {
			name = string(s.ID)
		}
		out = append(out, paneTab{sid: s.ID, name: name, bucket: state[s.ID]})
	}
	return out
}

var (
	styTabCur  = lipgloss.NewStyle().Foreground(colInk).Background(colAccent).Bold(true)
	styTabIdle = lipgloss.NewStyle().Foreground(colText)
)

// renderTabs is the pane view's status row when there are tabs to show.
func (pv *paneView) renderTabs() string {
	pv.hits = pv.hits[:0]
	right := pv.prefixHint("?") + " keys"
	rightStyle := styDim
	switch pv.mode() {
	case input.ModeCommand:
		right, rightStyle = "COMMAND · press a key, ? lists them", styBand
	case input.ModeCopy:
		right, rightStyle = "SCROLLBACK", styBlocked
	}
	budget := pv.w - displayWidth(right) - 1
	if budget < 12 {
		budget, right = pv.w, ""
	}

	var b strings.Builder
	x := 0
	add := func(text string, st lipgloss.Style, kind tabKind, sid session.ID) bool {
		w := displayWidth(text)
		if x+w > budget {
			return false
		}
		b.WriteString(st.Render(text))
		pv.hits = append(pv.hits, tabHit{x0: x, x1: x + w, kind: kind, sid: sid})
		x += w
		return true
	}
	add(" ≡ agents ", styTitle, tabConsole, "")
	if len(pv.tabs) > 1 {
		st := styTitle
		if pv.grid {
			st = styTabCur
		}
		add(" ▦ grid ", st, tabGrid, "")
	}
	for i, t := range pv.tabs {
		mark := ""
		st := styTabIdle
		switch t.bucket {
		case rank.BucketBlocked:
			mark, st = " !", styBlocked
		case rank.BucketWorking:
			mark = " ●"
		case rank.BucketDone:
			mark = " ✓"
		}
		if t.sid == pv.sid {
			st = styTabCur
		}
		if !add(fmt.Sprintf(" %d %s%s ", i+1, truncate(t.name, tabNameMax), mark), st, tabSession, t.sid) {
			// Out of room: say there are more rather than silently hiding them.
			if x+2 <= budget {
				b.WriteString(styDim.Render(" …"))
				x += 2
			}
			break
		}
	}
	add(" + ", styTitle, tabNew, "")

	// Whatever hv has to say about this pane goes in the space that is left.
	var bits []string
	if s, ok := pv.slot(pv.focused()); ok && s.info.Exited {
		bits = append(bits, "focused pane "+exitSummary(s.info))
	}
	switch {
	case pv.grid && pv.gridHidden > 0:
		bits = append(bits, fmt.Sprintf("%d more do not fit: alt+number shows one", pv.gridHidden))
	case pv.grid:
	case len(pv.slots) > 1:
		bits = append(bits, fmt.Sprintf("%d panes", len(pv.slots)))
	}
	for _, s := range []string{pv.note, pv.status} {
		if s != "" {
			bits = append(bits, s)
		}
	}
	if pv.err != nil {
		bits = append(bits, "manager: "+pv.err.Error())
	}
	if fill := budget - x; fill > 0 {
		mid := ""
		if len(bits) > 0 {
			mid = " " + strings.Join(bits, " · ")
		}
		b.WriteString(styDim.Render(padRight(truncate(mid, fill), fill)))
	}
	if right != "" {
		b.WriteString(styDim.Render(" ") + rightStyle.Render(right))
	}
	return b.String()
}

// tabClick resolves a press on the tab strip.
func (pv *paneView) tabClick(x int) (paneAction, tea.Cmd) {
	for _, h := range pv.hits {
		if x < h.x0 || x >= h.x1 {
			continue
		}
		switch h.kind {
		case tabConsole:
			return paneConsole, nil
		case tabNew:
			return paneProjects, nil
		case tabGrid:
			return paneGrid, nil
		case tabSession:
			if pv.grid {
				pv.gridFocus(h.sid)
				return paneStay, nil
			}
			if h.sid == pv.sid {
				return paneStay, nil
			}
			sid := h.sid
			return paneStay, func() tea.Msg { return paneSessionMsg{ID: sid} }
		}
	}
	return paneStay, nil
}

// directKey handles the no-prefix chords in the pane view. It reports whether
// the key was one of hv's; every other key goes on to the agent.
func (m *model) directKey(key string) (tea.Cmd, bool) {
	tabs := m.sessions
	goTo := func(i int) tea.Cmd {
		if i < 0 || i >= len(tabs) {
			m.panes.status = fmt.Sprintf("no agent %d", i+1)
			m.panes.scr.dirty = true
			return nil
		}
		sid := tabs[i].ID
		if m.panes.grid {
			m.panes.gridFocus(sid)
			return nil
		}
		if sid == m.panes.sid {
			return nil
		}
		return func() tea.Msg { return paneSessionMsg{ID: sid} }
	}
	at := 0
	for i, s := range tabs {
		if s.ID == m.panes.sid {
			at = i
		}
	}
	switch key {
	case "alt+0":
		m.leavePanes()
		return nil, true
	case "alt+g":
		return m.toggleGrid(), true
	case "ctrl+pgdown":
		if n := len(tabs); n > 0 {
			return goTo((at + 1) % n), true
		}
		return nil, true
	case "ctrl+pgup":
		if n := len(tabs); n > 0 {
			return goTo((at - 1 + n) % n), true
		}
		return nil, true
	}
	if len(key) == 5 && strings.HasPrefix(key, "alt+") && key[4] >= '1' && key[4] <= '9' {
		return goTo(int(key[4] - '1')), true
	}
	return nil, false
}

// consoleMouse is the mouse in the Console: the agent list and the project
// picker. A click selects; a click on what is already selected opens it — a
// double-click without a timer, so it works the same over a slow connection.
func (m *model) consoleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.attaching {
		return m, nil
	}
	mouse := msg.Mouse()
	delta := 0
	click := false
	switch msg.(type) {
	case tea.MouseWheelMsg:
		switch mouse.Button {
		case tea.MouseWheelUp:
			delta = -1
		case tea.MouseWheelDown:
			delta = 1
		}
	case tea.MouseClickMsg:
		click = mouse.Button == tea.MouseLeft
	}

	switch m.mode {
	case modeList, modeFilter:
		items := m.visible()
		if delta != 0 {
			m.focusID = moveFocus(items, m.focusID, delta)
			return m, m.refreshLogs()
		}
		if !click || mouse.X >= m.listW {
			return m, nil
		}
		line := mouse.Y - m.listTop
		if line < 0 || line >= len(m.listHit) {
			return m, nil
		}
		row := m.listHit[line]
		if row < 0 || row >= len(items) {
			return m, nil
		}
		_, focused := resolveFocus(items, m.focusID)
		id := items[row].Session.ID
		if id == focused {
			return m, m.activate()
		}
		m.focusID = id
		return m, m.refreshLogs()

	case modeProjects:
		list := m.shownProjects()
		if delta != 0 {
			if i := m.projIdx + delta; i >= 0 && i < len(list) {
				m.projIdx = i
			}
			return m, nil
		}
		if !click {
			return m, nil
		}
		i := m.projTop + mouse.Y - m.listTop - m.projRowY
		if i < m.projTop || i >= len(list) {
			return m, nil
		}
		if i == m.projIdx {
			return m.openProject(list[i])
		}
		m.projIdx = i

	case modeSettings:
		if delta != 0 {
			if i := m.setIdx + delta; i >= 0 && i < len(settings) {
				m.setIdx = i
			}
			return m, nil
		}
		if i := mouse.Y - m.listTop - settingsRowY; click && i >= 0 && i < len(settings) {
			m.setIdx = i
			m.toggleSetting(i)
		}
	}
	return m, nil
}

// isTabRow reports whether a mouse event is a plain press on the tab strip.
func (pv *paneView) isTabRow(ev pane.MouseEvent) bool {
	return len(pv.tabs) > 0 && ev.Y == pv.h-1 && ev.Action == pane.MousePress && !input.IsWheel(ev.Button)
}
