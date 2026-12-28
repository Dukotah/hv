package ui

import (
	"fmt"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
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
	tabWorkspace
)

// paneTab is one agent in the tab strip.
type paneTab struct {
	sid      session.ID
	name     string
	bucket   rank.Bucket
	exitMark string
}

type tabHit struct {
	x0, x1 int
	kind   tabKind
	sid    session.ID
	ws     string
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

func hasSession(list []session.Info, id session.ID) bool {
	for _, s := range list {
		if s.ID == id {
			return true
		}
	}
	return false
}

func dropSession(list []session.Info, id session.ID) []session.Info {
	out := make([]session.Info, 0, len(list))
	for _, s := range list {
		if s.ID != id {
			out = append(out, s)
		}
	}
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
		t := paneTab{sid: s.ID, name: name, bucket: state[s.ID]}
		// The fleet's finished bucket cannot distinguish task completion from
		// a dead process. The focused pane is authoritative about its own exit.
		if p, ok := gridPane(s); ok && p.Exited {
			switch {
			case p.ExitCode > 0 || p.ExitErr != "":
				t.exitMark = "✗"
			case p.ExitCode == 0:
				t.exitMark = "✓"
			default:
				t.exitMark = "?"
			}
		}
		out = append(out, t)
	}
	return out
}

var (
	styTabCur  = lipgloss.NewStyle().Foreground(colInk).Background(colAccent).Bold(true)
	styTabIdle = lipgloss.NewStyle().Foreground(colText)
)

// waitingElsewhere is how many OTHER agents in the strip are waiting on the
// user: the number worth interrupting them with, wherever they are.
func (pv *paneView) waitingElsewhere() int {
	n := 0
	for _, t := range pv.tabs {
		if t.bucket == rank.BucketBlocked && t.sid != pv.sid {
			n++
		}
	}
	return n
}

// renderTabs is the pane view's status row when there are tabs to show.
func (pv *paneView) renderTabs() string {
	pv.hits = pv.hits[:0]
	right := pv.prefixHint("?") + " keys"
	rightStyle := styDim
	switch pv.mode() {
	case input.ModeCommand:
		right, rightStyle = pv.modeWords(), styBand
	case input.ModeCopy:
		right, rightStyle = pv.modeWords(), styBlocked
	}
	// Another agent waiting on you is the one thing worth saying from inside
	// this one, with the key that goes there. It outranks the help hint when
	// there is room for only one.
	wait := ""
	if n := pv.waitingElsewhere(); n > 0 && pv.mode() == input.ModePassthrough {
		wait = fmt.Sprintf(" %d waiting · alt+w ", n)
	}
	tail := func() int {
		t := displayWidth(wait)
		if right != "" {
			t += 1 + displayWidth(right)
		}
		return t
	}
	budget := pv.w - tail()
	if budget < 12 && right != "" && wait != "" {
		right = ""
		budget = pv.w - tail()
	}
	if budget < 12 {
		budget, right, wait = pv.w, "", ""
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
	labels := make([]string, len(pv.tabs))
	styles := make([]lipgloss.Style, len(pv.tabs))
	cur := -1
	for i, t := range pv.tabs {
		mark := ""
		st := styTabIdle
		if t.exitMark != "" {
			mark = " " + t.exitMark
		} else {
			switch t.bucket {
			case rank.BucketBlocked:
				mark, st = " !", styBlocked
			case rank.BucketWorking:
				mark = " ●"
			case rank.BucketDone:
				mark = " ✓"
			}
		}
		if t.sid == pv.sid {
			st, cur = styTabCur, i
		}
		labels[i] = fmt.Sprintf(" %d %s%s ", i+1, truncate(t.name, tabNameMax), mark)
		styles[i] = st
	}
	// The strip scrolls to keep the CURRENT agent's tab on it. It used to
	// always start at tab 1, so on an 80-column window with a dozen agents the
	// tab of the agent on screen was cut off: the one row that says where you
	// are did not say it. " + " always keeps its three cells, and on a window
	// too narrow for both, the help hint gives way to the current tab.
	const plusW = 3
	if cur >= 0 && right != "" && budget-x-plusW < displayWidth(labels[cur])+2 {
		right = ""
		budget = pv.w - tail()
	}
	allTabsW := 0
	for _, lbl := range labels {
		allTabsW += displayWidth(lbl)
	}
	curTabW := 0
	if cur >= 0 {
		curTabW = displayWidth(labels[cur])
	}
	wsReserve := pv.wsStatusReserve(budget, x, plusW, allTabsW, curTabW)
	tabBudget := budget - wsReserve
	room := tabBudget - x - plusW
	start := 0
	for cur >= 0 && start < cur {
		w := 2 // the trailing " …"
		if start > 0 {
			w += 2 // the leading one
		}
		for i := start; i <= cur; i++ {
			w += displayWidth(labels[i])
		}
		if w <= room {
			break
		}
		start++
	}
	if start > 0 && x+2 <= tabBudget-plusW {
		b.WriteString(styDim.Render(" …"))
		x += 2
	}
	for i := start; i < len(pv.tabs); i++ {
		if x+displayWidth(labels[i]) > tabBudget-plusW {
			// Out of room: say there are more rather than silently hiding them.
			if x+2 <= tabBudget-plusW {
				b.WriteString(styDim.Render(" …"))
				x += 2
			}
			break
		}
		add(labels[i], styles[i], tabSession, pv.tabs[i].sid)
	}
	add(" + ", styTitle, tabNew, "")
	if pv.showWorkspaces() {
		x = pv.renderWorkspaceStrip(&b, x, budget-x)
	}

	// Whatever hv has to say about this pane goes in the space that is left.
	var bits []string
	if s, ok := pv.slot(pv.focused()); ok && s.info.Exited {
		bits = append(bits, pv.exitBit(s.info, budget-x-1))
	}
	switch {
	case pv.grid && pv.gridHidden > 0:
		// Short, because it shares the row with the tabs and was the first
		// thing cut ("8…" on an 80-column window).
		// The longest wording that fits: cut to "+…" it said nothing (seen at
		// 80 columns with a dozen agents).
		hidden := fmt.Sprintf("+%d", pv.gridHidden)
		if displayWidth(hidden)+1 > budget-x && right != "" {
			// Which agents are off screen outranks the help hint.
			budget += 1 + displayWidth(right)
			right = ""
		}
		for _, v := range []string{hidden + " not shown: alt+number", hidden + " not shown", hidden + " more"} {
			if displayWidth(v)+1 <= budget-x {
				hidden = v
				break
			}
		}
		bits = append(bits, hidden)
	case pv.grid:
	case len(pv.slots) > 1:
		bits = append(bits, fmt.Sprintf("%d panes", len(pv.slots)))
	case pv.info.Zoomed != "" && len(pv.info.Panes) > 1:
		// Otherwise nothing on screen says the other panes still exist.
		bits = append(bits, fmt.Sprintf("zoomed: 1 of %d panes", len(pv.info.Panes)))
	}
	for _, s := range []string{pv.note, pv.status} {
		if s != "" {
			bits = append(bits, s)
		}
	}
	if pv.err != nil {
		bits = append(bits, "hv: "+pv.err.Error())
	}
	if fill := budget - x; fill > 0 {
		mid := ""
		if len(bits) > 0 {
			mid = " " + strings.Join(bits, " · ")
		}
		b.WriteString(styDim.Render(padRight(truncate(mid, fill), fill)))
	}
	if wait != "" {
		b.WriteString(styBand.Render(wait))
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
		case tabWorkspace:
			if h.ws == "" {
				return pv.openWorkspacePicker()
			}
			return paneStay, pv.switchWorkspaceCmd(h.ws)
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
	case "alt+w":
		// The agent that needs you, from inside any other: one key, no prefix.
		tabs := m.buildTabs()
		for i := 1; i <= len(tabs); i++ {
			t := tabs[(at+i)%len(tabs)]
			if t.bucket == rank.BucketBlocked && t.sid != m.panes.sid {
				if m.panes.grid {
					m.panes.gridFocus(t.sid)
					return nil, true
				}
				sid := t.sid
				return func() tea.Msg { return paneSessionMsg{ID: sid} }, true
			}
		}
		m.panes.status = "nothing else is waiting on you"
		m.panes.scr.dirty = true
		return nil, true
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

// consoleTabKey gives the agent list the same alt+number chords an agent has.
// They used to work only from inside an agent, so alt+2 from the list — the
// place you land after alt+0 — did nothing at all; "agent 2" has to be one
// chord from anywhere. (alt+w and alt+g are ordinary bindings in keys.go.)
func (m *model) consoleTabKey(key string) (tea.Cmd, bool) {
	if !m.ownsPanes() || len(key) != 5 || !strings.HasPrefix(key, "alt+") || key[4] < '0' || key[4] > '9' {
		return nil, false
	}
	if key[4] == '0' {
		return nil, true // already here
	}
	i := int(key[4] - '1')
	if i >= len(m.sessions) {
		m.status = fmt.Sprintf("no agent %d", i+1)
		return nil, true
	}
	m.status = ""
	m.enterPanes(m.sessions[i].ID)
	return tea.Batch(m.resizeCmd(m.width, m.height), m.paneTickCmd()), true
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
