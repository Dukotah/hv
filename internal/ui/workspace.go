package ui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Session workspaces (#71): a lightweight picker submode opened by one free
// command-mode key (`ctrl+] t`), plus a bounded workspace strip on the status
// row that never crowds out the agent tabs.
//
// All mutations go through [session.Workspacer] off the render path (via
// mgrCmd -> paneMsg) so the pane view stays thread-safe and older managers or
// older daemons degrade with a clear explanation instead of sending unknown
// protocol verbs.

type wsPickerMode uint8

const (
	wsPickList wsPickerMode = iota
	wsPickCreate
	wsPickRename
	wsPickMove
)

type workspacePicker struct {
	mode      wsPickerMode
	idx       int
	input     []rune
	renameOld string
	movePane  session.PaneID
	note      string
}

func (p *workspacePicker) isEditing() bool {
	return p != nil && (p.mode == wsPickCreate || p.mode == wsPickRename)
}

// Keep the highlighted workspace when another client closes an earlier row.
// On a rename the old name is gone, so keep the position instead.
func (p *workspacePicker) followSelection(before, after []session.WorkspaceInfo) {
	if p == nil || p.idx >= len(before) {
		return
	}
	for i, w := range after {
		if w.Name == before[p.idx].Name {
			p.idx = i
			return
		}
	}
}

// workspaceSupport is an optional check a remote Manager implements to report
// whether the connected daemon advertises FeatureWorkspaces before any verb is
// sent on the wire.
type workspaceSupport interface {
	SupportsWorkspaces() bool
}

// totalPanes returns the total number of panes across every workspace in the
// session. When an older Manager omits Workspaces, it falls back to len(Panes).
func totalPanes(in session.Info) int {
	n := len(in.Panes)
	if len(in.Workspaces) == 0 {
		return n
	}
	sum := 0
	for _, w := range in.Workspaces {
		sum += w.Panes
	}
	return max(sum, n)
}

func sameWorkspaces(a, b []session.WorkspaceInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// workspacesList returns the session's workspaces in order, always yielding at
// least one entry so the picker has something sensible to list.
func (pv *paneView) workspacesList() []session.WorkspaceInfo {
	if len(pv.info.Workspaces) > 0 {
		return pv.info.Workspaces
	}
	name := pv.info.Workspace
	if name == "" {
		name = "main"
	}
	return []session.WorkspaceInfo{{Name: name, Panes: len(pv.info.Panes)}}
}

func (pv *paneView) activeWorkspaceIndex(list []session.WorkspaceInfo) int {
	for i, w := range list {
		if w.Name == pv.info.Workspace {
			return i
		}
	}
	return 0
}

// showWorkspaces reports whether the status row should show workspaces for the
// current session. A single default "main" workspace (or an older Manager that
// reports none) takes zero space on the status row and adds zero idle work.
func (pv *paneView) showWorkspaces() bool {
	if pv.grid || pv.float || len(pv.info.Workspaces) == 0 {
		return false
	}
	if len(pv.info.Workspaces) > 1 {
		return true
	}
	name := pv.info.Workspaces[0].Name
	return name != "" && name != "main"
}

// workspacer returns the session.Workspacer capability for pv.mgr, or a clear
// jargon-free explanation why workspaces cannot be used here.
func (pv *paneView) workspacer() (session.Workspacer, string) {
	if pv.float {
		return nil, "not in the overseer panel: open the overseer full screen (enter on its row) for that"
	}
	if pv.grid {
		return nil, "open this agent first (" + pv.prefixHint("z") + "), then switch workspaces"
	}
	if pv.mgr == nil {
		return nil, "this view is read-only: hv is not connected to the agents"
	}
	ws, ok := pv.mgr.(session.Workspacer)
	if !ok {
		return nil, "this view does not support workspaces"
	}
	if sup, ok := pv.mgr.(workspaceSupport); ok && !sup.SupportsWorkspaces() {
		return nil, "restart hv to enable workspaces"
	}
	return ws, ""
}

// openWorkspacePicker opens the workspace picker submode, or sets pv.status
// explaining why workspaces are unavailable.
func (pv *paneView) openWorkspacePicker() (paneAction, tea.Cmd) {
	if _, why := pv.workspacer(); why != "" {
		pv.status = why
		pv.scr.dirty = true
		return paneStay, nil
	}
	list := pv.workspacesList()
	pv.ws = &workspacePicker{
		mode: wsPickList,
		idx:  pv.activeWorkspaceIndex(list),
	}
	pv.status = ""
	pv.lastFrame = ""
	pv.scr.dirty = true
	return paneStay, nil
}

func (pv *paneView) closeWorkspacePicker() {
	if pv.ws == nil {
		return
	}
	pv.ws = nil
	pv.full = true
	pv.lastFrame = ""
	pv.scr.dirty = true
}

// wsKey routes one key press while the workspace picker submode is open.
func (pv *paneView) wsKey(k tea.KeyPressMsg) (paneAction, tea.Cmd) {
	p := pv.ws
	if p == nil {
		return paneStay, nil
	}
	list := pv.workspacesList()
	if p.idx >= len(list) {
		p.idx = max(0, len(list)-1)
	}
	pv.lastFrame = ""
	pv.scr.dirty = true

	if p.isEditing() {
		return pv.wsPromptKey(k)
	}
	if p.mode == wsPickMove {
		return pv.wsMoveKey(k, list)
	}

	ks := k.String()
	switch ks {
	case "esc", "q":
		pv.closeWorkspacePicker()
		return paneStay, nil
	case "j", "down":
		if p.idx+1 < len(list) {
			p.idx++
		}
		p.note = ""
		return paneStay, nil
	case "k", "up":
		if p.idx > 0 {
			p.idx--
		}
		p.note = ""
		return paneStay, nil
	case "enter":
		target := list[p.idx].Name
		pv.closeWorkspacePicker()
		return paneStay, pv.switchWorkspaceCmd(target)
	case "]", "tab":
		if len(list) <= 1 {
			p.note = "only one workspace: press n to create one"
			return paneStay, nil
		}
		next := (pv.activeWorkspaceIndex(list) + 1) % len(list)
		pv.closeWorkspacePicker()
		return paneStay, pv.switchWorkspaceCmd(list[next].Name)
	case "[", "shift+tab":
		if len(list) <= 1 {
			p.note = "only one workspace: press n to create one"
			return paneStay, nil
		}
		prev := (pv.activeWorkspaceIndex(list) - 1 + len(list)) % len(list)
		pv.closeWorkspacePicker()
		return paneStay, pv.switchWorkspaceCmd(list[prev].Name)
	case "n":
		p.mode = wsPickCreate
		p.input = p.input[:0]
		p.note = ""
		return paneStay, nil
	case "r":
		p.mode = wsPickRename
		p.renameOld = list[p.idx].Name
		p.input = []rune(p.renameOld)
		p.note = ""
		return paneStay, nil
	case "m":
		pid := pv.focused()
		if pid == "" {
			p.note = "no pane in this workspace to move"
			return paneStay, nil
		}
		if len(list) <= 1 {
			p.note = "create another workspace first (n)"
			return paneStay, nil
		}
		p.mode = wsPickMove
		p.movePane = pid
		p.note = ""
		for i, w := range list {
			if w.Name != pv.info.Workspace {
				p.idx = i
				break
			}
		}
		return paneStay, nil
	case "x", "d":
		target := list[p.idx]
		pv.closeWorkspacePicker()
		// Counts in the picker may already be stale. The mux checks
		// whether the workspace can be closed under the session lock.
		return paneStay, pv.closeWorkspaceCmd(target.Name)
	}
	if len(ks) == 1 && ks[0] >= '1' && ks[0] <= '9' {
		i := int(ks[0] - '1')
		if i >= len(list) {
			p.note = fmt.Sprintf("no workspace %d", i+1)
			return paneStay, nil
		}
		target := list[i].Name
		pv.closeWorkspacePicker()
		return paneStay, pv.switchWorkspaceCmd(target)
	}
	return paneStay, nil
}

func (pv *paneView) wsMoveKey(k tea.KeyPressMsg, list []session.WorkspaceInfo) (paneAction, tea.Cmd) {
	p := pv.ws
	ks := k.String()
	moveTo := func(i int) (paneAction, tea.Cmd) {
		if i < 0 || i >= len(list) {
			p.note = fmt.Sprintf("no workspace %d", i+1)
			return paneStay, nil
		}
		dst := list[i].Name
		if dst == pv.info.Workspace {
			p.note = "pane is already in " + dst
			return paneStay, nil
		}
		pid := p.movePane
		pv.closeWorkspacePicker()
		return paneStay, pv.movePaneWorkspaceCmd(pid, dst)
	}
	switch ks {
	case "esc", "q":
		p.mode = wsPickList
		p.note = ""
		return paneStay, nil
	case "j", "down":
		if p.idx+1 < len(list) {
			p.idx++
		}
		p.note = ""
		return paneStay, nil
	case "k", "up":
		if p.idx > 0 {
			p.idx--
		}
		p.note = ""
		return paneStay, nil
	case "enter":
		return moveTo(p.idx)
	}
	if len(ks) == 1 && ks[0] >= '1' && ks[0] <= '9' {
		return moveTo(int(ks[0] - '1'))
	}
	return paneStay, nil
}

func (pv *paneView) wsPromptKey(k tea.KeyPressMsg) (paneAction, tea.Cmd) {
	p := pv.ws
	switch k.String() {
	case "esc", "ctrl+c", "ctrl+g":
		p.mode = wsPickList
		p.note = ""
		return paneStay, nil
	case "enter":
		name := strings.TrimSpace(string(p.input))
		if p.mode == wsPickCreate {
			pv.closeWorkspacePicker()
			return paneStay, pv.createWorkspaceCmd(name)
		}
		if name == "" {
			p.note = "workspace name cannot be empty"
			return paneStay, nil
		}
		old := p.renameOld
		pv.closeWorkspacePicker()
		return paneStay, pv.renameWorkspaceCmd(old, name)
	case "backspace", "ctrl+h":
		if len(p.input) > 0 {
			p.input = p.input[:len(p.input)-1]
		}
		p.note = ""
		return paneStay, nil
	case "ctrl+u":
		p.input = p.input[:0]
		p.note = ""
		return paneStay, nil
	default:
		key := k.Key()
		if key.Mod&(tea.ModCtrl|tea.ModAlt) != 0 {
			return paneStay, nil
		}
		if t := key.Text; t != "" {
			p.input = append(p.input, []rune(t)...)
			p.note = ""
		} else if k.String() == "space" {
			p.input = append(p.input, ' ')
			p.note = ""
		}
		return paneStay, nil
	}
}

func (pv *paneView) resetBeforeWorkspaceChange() {
	pv.dispFor = ""
	pv.drag = nil
	if pv.copy != nil {
		pv.leaveScroll()
	}
	pv.full = true
	pv.lastFrame = ""
}

func (pv *paneView) createWorkspaceCmd(name string) tea.Cmd {
	ws, why := pv.workspacer()
	if why != "" {
		pv.status = why
		pv.scr.dirty = true
		return nil
	}
	sid := pv.sid
	pv.resetBeforeWorkspaceChange()
	return pv.mgrCmd("create workspace", func(ctx context.Context) error {
		_, err := ws.CreateWorkspace(ctx, sid, name)
		return err
	})
}

func (pv *paneView) renameWorkspaceCmd(oldName, newName string) tea.Cmd {
	ws, why := pv.workspacer()
	if why != "" {
		pv.status = why
		pv.scr.dirty = true
		return nil
	}
	sid := pv.sid
	return pv.mgrCmd("rename workspace", func(ctx context.Context) error {
		_, err := ws.RenameWorkspace(ctx, sid, oldName, newName)
		return err
	})
}

func (pv *paneView) switchWorkspaceCmd(name string) tea.Cmd {
	ws, why := pv.workspacer()
	if why != "" {
		pv.status = why
		pv.scr.dirty = true
		return nil
	}
	if name == pv.info.Workspace {
		return nil
	}
	sid := pv.sid
	pv.resetBeforeWorkspaceChange()
	return pv.mgrCmd("switch workspace", func(ctx context.Context) error {
		_, err := ws.SwitchWorkspace(ctx, sid, name)
		return err
	})
}

func (pv *paneView) closeWorkspaceCmd(name string) tea.Cmd {
	ws, why := pv.workspacer()
	if why != "" {
		pv.status = why
		pv.scr.dirty = true
		return nil
	}
	sid := pv.sid
	pv.resetBeforeWorkspaceChange()
	return pv.mgrCmd("close workspace", func(ctx context.Context) error {
		_, err := ws.CloseWorkspace(ctx, sid, name)
		return err
	})
}

func (pv *paneView) movePaneWorkspaceCmd(pid session.PaneID, target string) tea.Cmd {
	ws, why := pv.workspacer()
	if why != "" {
		pv.status = why
		pv.scr.dirty = true
		return nil
	}
	sid := pv.sid
	pv.resetBeforeWorkspaceChange()
	return pv.mgrCmd("move pane", func(ctx context.Context) error {
		_, err := ws.MovePaneToWorkspace(ctx, sid, pid, target)
		return err
	})
}

// ---------------------------------------------------------------- picker render

func (pv *paneView) renderWorkspacePicker(base string) string {
	p := pv.ws
	list := pv.workspacesList()
	if p.idx >= len(list) {
		p.idx = max(0, len(list)-1)
	}

	title := "Workspaces — " + pv.sessionLabel()
	if p.mode == wsPickMove {
		title = "Move pane to workspace"
	}

	var hint string
	switch p.mode {
	case wsPickCreate, wsPickRename:
		hint = "enter confirm · ctrl+u clear · esc cancel"
	case wsPickMove:
		hint = "1-9 / enter move here · esc cancel"
	default:
		hint = "1-9/enter switch · [/] prev/next · n new · r rename · m move · x close · esc back"
	}

	// Build interior lines in plain text with styling, truncated strictly to
	// innerW so no line ever wraps or escapes the box.
	if pv.w < 32 || pv.h < 9 {
		return pv.renderWorkspaceCompact(title, list, hint)
	}

	boxW := min(max(pv.w-4, 30), 76)
	innerW := boxW - 4 // border + 1 space padding each side

	// Available rows for workspace entries: total body (pv.h - 1) minus border
	// (2), header+blank (2), optional prompt/note, and footer (2).
	extra := 0
	if p.isEditing() {
		extra += 2
	}
	if p.note != "" {
		extra += 1
	}
	maxListRows := max(1, (pv.h-1)-6-extra)
	visStart := 0
	if len(list) > maxListRows && p.idx >= maxListRows {
		visStart = p.idx - maxListRows + 1
	}
	visEnd := min(len(list), visStart+maxListRows)

	var body []string
	body = append(body, styTitle.Render(padRight(truncate(title, innerW), innerW)))
	body = append(body, strings.Repeat(" ", innerW))
	for i := visStart; i < visEnd; i++ {
		w := list[i]
		cursor := "  "
		st := styText
		if i == p.idx {
			cursor = "▸ "
			st = styCursor
		}
		activeMark := "  "
		if w.Name == pv.info.Workspace {
			activeMark = " *"
		}
		count := "empty"
		if w.Panes == 1 {
			count = "1 pane"
		} else if w.Panes > 1 {
			count = fmt.Sprintf("%d panes", w.Panes)
		}
		num := fmt.Sprintf("%d ", i+1)
		nameRoom := max(4, innerW-displayWidth(cursor)-displayWidth(num)-displayWidth(activeMark)-displayWidth(count)-2)
		name := truncate(w.Name, nameRoom)
		left := cursor + num + name + activeMark
		gap := max(1, innerW-displayWidth(left)-displayWidth(count))
		row := truncate(left+strings.Repeat(" ", gap)+count, innerW)
		body = append(body, st.Render(padRight(row, innerW)))
	}
	if p.isEditing() {
		body = append(body, strings.Repeat(" ", innerW))
		lead := "New workspace (blank = auto): "
		if p.mode == wsPickRename {
			lead = fmt.Sprintf("Rename %q to: ", p.renameOld)
		}
		prompt := lead + string(p.input) + "▏"
		body = append(body, styTitle.Render(padRight(truncate(prompt, innerW), innerW)))
	}
	if p.note != "" {
		body = append(body, styBlocked.Render(padRight(truncate(p.note, innerW), innerW)))
	}
	body = append(body, strings.Repeat(" ", innerW))
	if displayWidth(hint) > innerW {
		switch p.mode {
		case wsPickList:
			hint = "1-9/enter switch · [/] step · n new · r rename · m move · x close · esc"
		}
	}
	body = append(body, styDim.Render(padRight(truncate(hint, innerW), innerW)))

	boxH := len(body) + 2
	topLine := styTitle.Render("┌" + strings.Repeat("─", boxW-2) + "┐")
	botLine := styTitle.Render("└" + strings.Repeat("─", boxW-2) + "┘")
	side := styTitle.Render("│")

	boxLines := make([]string, 0, boxH)
	boxLines = append(boxLines, topLine)
	for _, row := range body {
		boxLines = append(boxLines, side+" "+row+" "+side)
	}
	boxLines = append(boxLines, botLine)

	rect := pane.Region{
		X:      (pv.w - boxW) / 2,
		Y:      max(0, (pv.h-1-boxH)/2),
		Width:  boxW,
		Height: boxH,
	}
	return overlay(base, pv.w, pv.h, strings.Join(boxLines, "\n"), rect)
}

func (pv *paneView) renderWorkspaceCompact(title string, list []session.WorkspaceInfo, hint string) string {
	p := pv.ws
	out := []string{styTitle.Render(truncate(title, pv.w))}
	for i, w := range list {
		mark := " "
		if w.Name == pv.info.Workspace {
			mark = "*"
		}
		cur := " "
		if i == p.idx {
			cur = ">"
		}
		line := fmt.Sprintf("%s%d %s%s (%d)", cur, i+1, w.Name, mark, w.Panes)
		out = append(out, styText.Render(truncate(line, pv.w)))
	}
	if p.isEditing() {
		out = append(out, styTitle.Render(truncate("> "+string(p.input)+"▏", pv.w)))
	}
	if p.note != "" {
		out = append(out, styBlocked.Render(truncate(p.note, pv.w)))
	}
	out = append(out, styDim.Render(truncate(hint, pv.w)))
	return lines(out, pv.h)
}

// ---------------------------------------------------------------- status row

const wsNameMax = 12

// wsStatusReserve computes how many cells renderTabs should keep free for the
// workspace strip so workspaces stay visible without ever crowding out the
// current agent tab (or any agent tabs when all of them fit).
func (pv *paneView) wsStatusReserve(budget, leftUsed, plusW, allTabsW, curTabW int) int {
	if !pv.showWorkspaces() {
		return 0
	}
	ws := pv.info.Workspaces
	activeIdx := pv.activeWorkspaceIndex(ws)
	fullW := pv.wsFullWidth(ws, activeIdx)
	compactW := displayWidth(pv.wsCompactBadge(ws, activeIdx, true))
	tinyW := displayWidth(pv.wsCompactBadge(ws, activeIdx, false))

	allNeed := leftUsed + allTabsW + plusW
	if allNeed+fullW <= budget {
		return fullW
	}
	if allNeed+compactW <= budget {
		return compactW
	}
	// Many agent tabs: keep the current agent tab plus neighboring room first.
	curNeed := leftUsed + curTabW + 4 + plusW // +4 for possible leading/trailing " …"
	avail := budget - curNeed
	if avail >= compactW+12 {
		return compactW
	}
	if avail >= tinyW {
		return tinyW
	}
	return 0
}

func (pv *paneView) wsFullWidth(ws []session.WorkspaceInfo, activeIdx int) int {
	w := 3 // " │ "
	for i, item := range ws {
		if i > 0 {
			w++ // " "
		}
		w += displayWidth(wsItemLabel(i, item.Name, i == activeIdx, wsNameMax))
	}
	return w
}

func wsItemLabel(i int, name string, active bool, maxName int) string {
	n := truncate(name, maxName)
	if active {
		return fmt.Sprintf("[%d:%s]", i+1, n)
	}
	return fmt.Sprintf("%d:%s", i+1, n)
}

func (pv *paneView) wsCompactBadge(ws []session.WorkspaceInfo, activeIdx int, withName bool) string {
	if withName {
		return fmt.Sprintf(" │ [%d/%d:%s]", activeIdx+1, len(ws), truncate(ws[activeIdx].Name, 8))
	}
	return fmt.Sprintf(" │ [%d/%d]", activeIdx+1, len(ws))
}

// renderWorkspaceStrip renders the workspace items into b starting at column x
// within room cells, recording click hits. It degrades cleanly from the full
// list to shortened names or an active-workspace badge.
func (pv *paneView) renderWorkspaceStrip(b *strings.Builder, x, room int) int {
	if !pv.showWorkspaces() || room < 7 {
		return x
	}
	ws := pv.info.Workspaces
	activeIdx := pv.activeWorkspaceIndex(ws)

	// Try full list at standard name width, then shorter name width.
	for _, maxN := range []int{wsNameMax, 7} {
		labels := make([]string, len(ws))
		total := 3 // " │ "
		for i, item := range ws {
			labels[i] = wsItemLabel(i, item.Name, i == activeIdx, maxN)
			if i > 0 {
				total++
			}
			total += displayWidth(labels[i])
		}
		if total <= room {
			b.WriteString(styDim.Render(" │ "))
			x += 3
			for i, lbl := range labels {
				if i > 0 {
					b.WriteString(styDim.Render(" "))
					x++
				}
				st := styTabIdle
				if i == activeIdx {
					st = styTitle
				}
				w := displayWidth(lbl)
				b.WriteString(st.Render(lbl))
				pv.hits = append(pv.hits, tabHit{x0: x, x1: x + w, kind: tabWorkspace, ws: ws[i].Name})
				x += w
			}
			return x
		}
	}

	// Compact badge with active workspace name, then numeric-only badge.
	for _, withName := range []bool{true, false} {
		badge := pv.wsCompactBadge(ws, activeIdx, withName)
		w := displayWidth(badge)
		if w <= room {
			b.WriteString(styDim.Render(" │ "))
			pill := badge[len(" │ "):]
			b.WriteString(styTitle.Render(pill))
			pv.hits = append(pv.hits, tabHit{x0: x + 3, x1: x + w, kind: tabWorkspace})
			return x + w
		}
	}
	return x
}

// workspaceSummary formats the workspace strip as plain text for renderStatus
// (the tab-less status row).
func (pv *paneView) workspaceSummary(room int) string {
	if !pv.showWorkspaces() || room < 5 {
		return ""
	}
	ws := pv.info.Workspaces
	activeIdx := pv.activeWorkspaceIndex(ws)
	for _, maxN := range []int{wsNameMax, 7} {
		parts := make([]string, len(ws))
		for i, item := range ws {
			parts[i] = wsItemLabel(i, item.Name, i == activeIdx, maxN)
		}
		s := strings.Join(parts, " ")
		if displayWidth(s) <= room {
			return s
		}
	}
	for _, s := range []string{
		fmt.Sprintf("[%d/%d:%s]", activeIdx+1, len(ws), truncate(ws[activeIdx].Name, 8)),
		fmt.Sprintf("[%d/%d]", activeIdx+1, len(ws)),
	} {
		if displayWidth(s) <= room {
			return s
		}
	}
	return ""
}
