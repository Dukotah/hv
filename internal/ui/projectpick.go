package ui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/projects"
)

// The project picker: `o` in the Inbox.
//
// `n` starts an agent "here", and "here" is wherever the focused row or the
// Console happens to be — fine for a second agent in the same repository,
// useless for the first one in a different repository. The picker is the other
// half: every repository under the user's project roots, newest first, narrowed
// by typing, and enter either opens the agent that is already running there or
// starts one. The user names a project; hv does the `cd`.

// projectsMsg delivers the scan the picker asked for.
type projectsMsg struct {
	list []projects.Project
}

// projectScanBudget bounds the disk walk. It runs off the UI goroutine, so a
// slow disk costs a short list, never a frozen Console.
const projectScanBudget = 4 * time.Second

func (m *model) projectsCmd() tea.Cmd {
	roots := m.projectRoots
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = projectsMsg{}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), projectScanBudget)
		defer cancel()
		return projectsMsg{list: projects.Find(ctx, roots)}
	}
}

// openProjects enters the picker and starts the scan.
func (m *model) openProjects() tea.Cmd {
	m.mode = modeProjects
	m.projQuery, m.projIdx = "", 0
	m.projLoading = true
	m.status = ""
	return m.projectsCmd()
}

// shownProjects is the list as drawn: fuzzy-filtered, best match first; with no
// query, the scan's own order (most recently touched first).
func (m *model) shownProjects() []projects.Project {
	q := strings.TrimSpace(m.projQuery)
	if q == "" {
		return m.projList
	}
	type hit struct {
		p     projects.Project
		score int
		order int
	}
	var hits []hit
	for i, p := range m.projList {
		// The name is what people type; the path is the tiebreak that lets
		// "work/api" find the right one of two repos called api.
		score, ok := fuzzyMatch(q, p.Name)
		if !ok {
			if score, ok = fuzzyMatch(q, p.Dir); !ok {
				continue
			}
			score -= 1000
		}
		hits = append(hits, hit{p, score, i})
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].order < hits[j].order
	})
	out := make([]projects.Project, len(hits))
	for i, h := range hits {
		out[i] = h.p
	}
	return out
}

// handleProjectsKey is the picker's keyboard: type to narrow, arrows to move,
// enter to open, esc to leave.
func (m *model) handleProjectsKey(cmd keyCmd) (tea.Model, tea.Cmd) {
	list := m.shownProjects()
	switch cmd.Action {
	case actQuit:
		return m, tea.Quit
	case actTextCancel:
		m.mode = modeList
		return m, nil
	case actTextRune:
		m.projQuery += cmd.Text
		m.projIdx = 0
	case actTextBackspace:
		m.projQuery = trimLastRune(m.projQuery)
		m.projIdx = 0
	case actUp:
		if m.projIdx > 0 {
			m.projIdx--
		}
	case actDown:
		if m.projIdx < len(list)-1 {
			m.projIdx++
		}
	case actTextAccept:
		if m.projIdx < 0 || m.projIdx >= len(list) {
			return m, nil
		}
		return m.openProject(list[m.projIdx])
	}
	return m, nil
}

// openProject goes to the agent in a project, starting one if there is none.
//
// "Already there" is decided by name, because hv names a session after its
// directory: a session called api is the agent in the api repository. Two
// repositories with the same base name therefore share one slot, which is the
// honest limit of a name-keyed picker and is why the path is on screen.
func (m *model) openProject(p projects.Project) (tea.Model, tea.Cmd) {
	m.mode = modeList
	if !m.ownsPanes() {
		m.status = "hv's background service is not running, so it cannot start an agent here: run hv new"
		return m, nil
	}
	if sid, ok := m.owned[p.Name]; ok {
		m.status = "opened " + p.Name
		m.enterPanes(sid)
		return m, tea.Batch(m.resizeCmd(m.width, m.height), m.paneTickCmd())
	}
	m.status = fmt.Sprintf("starting %s in %s...", strings.Join(defaultPaneCommand, " "), p.Dir)
	return m, m.newHVSessionCmd(p.Name, p.Dir)
}

// renderProjects is the picker's body.
func (m *model) renderProjects(width, height int) string {
	out := make([]string, 0, height)
	out = append(out, styTitle.Render(truncate("open a project", width)))
	out = append(out, styText.Render(truncate("> "+m.projQuery+"█", width)), "")

	list := m.shownProjects()
	switch {
	case m.projLoading:
		out = append(out, styDim.Render(truncate("looking for git repositories...", width)))
	case len(m.projList) == 0:
		for _, l := range wrapPlain("No git repositories found. hv looks under: "+
			strings.Join(m.projectRoots, ", ")+". Set project_roots in the config file (`hv config` shows where) "+
			"to point it somewhere else.", width) {
			out = append(out, styDim.Render(l))
		}
	case len(list) == 0:
		out = append(out, styDim.Render(truncate("nothing matches", width)))
	}

	room := height - len(out) - 1
	if room < 1 {
		room = 1
	}
	top := 0
	if m.projIdx >= room {
		top = m.projIdx - room + 1
	}
	nameW := 0
	for _, p := range list {
		if w := displayWidth(p.Name); w > nameW {
			nameW = w
		}
	}
	if max := width / 3; nameW > max {
		nameW = max
	}
	m.projRowY, m.projTop = len(out), top
	for i := top; i < len(list) && i < top+room && !m.projLoading; i++ {
		p := list[i]
		cursor := "  "
		if i == m.projIdx {
			cursor = "▶ "
		}
		mark := "  "
		if _, running := m.owned[p.Name]; running {
			mark = "● "
		}
		name := padRight(truncate(p.Name, nameW), nameW)
		rest := width - displayWidth(cursor) - displayWidth(mark) - nameW - 2
		path := ""
		if rest > 8 {
			path = "  " + truncateLeft(p.Dir, rest)
		}
		if i == m.projIdx {
			out = append(out, styCursor.Render(cursor)+styDone.Render(mark)+styText.Bold(true).Render(name)+styDim.Render(path))
		} else {
			out = append(out, cursor+styDone.Render(mark)+styText.Render(name)+styDim.Render(path))
		}
	}
	for len(out) < height-1 {
		out = append(out, "")
	}
	out = append(out, styDim.Render(truncate("type to narrow · ↑/↓ move · enter open · esc back · ● has an agent running", width)))
	return lines(out, height)
}

// truncateLeft keeps the END of a path, which is the part that tells two
// projects apart, and marks the cut.
func truncateLeft(s string, width int) string {
	if displayWidth(s) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && displayWidth("…"+string(r)) > width {
		r = r[1:]
	}
	return "…" + string(r)
}
