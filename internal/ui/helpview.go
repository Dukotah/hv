package ui

import (
	"strings"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/session"
)

// What the screen says about the keyboard, in words.
//
// The status line used to name the input package's modes — PASSTHROUGH,
// COMMAND — which are true and mean nothing to someone who has not read the
// source. It now says what is true for the user: whose keys these are.
//
// And `?` lists the keys that need no prefix as well. They were in the docs
// and nowhere on screen, so the fastest way between agents (alt+number) was
// the one a user could not discover from inside hv.

// modeWords is the status line's account of where the next keystroke goes.
func (pv *paneView) modeWords() string {
	if pv.blurred {
		// The overseer panel with the keys on the Inbox: saying "typing into"
		// here would be the one lie this line exists to prevent.
		return "keys on the agent list · tab types here"
	}
	switch pv.mode() {
	case input.ModeCommand:
		return "HV COMMAND · press a key, ? lists them"
	case input.ModeCopy:
		return "SCROLLBACK · y copies, esc returns"
	}
	return "typing into " + pv.sessionLabel() + " · " + pv.prefixHint("?") + " keys"
}

// directHelp is one key that works without the prefix. probe is a key the
// tests press to prove the row is real; "" for mouse rows, which have their
// own tests.
type directHelp struct {
	keys, desc, probe string
	inList            bool // also works in the agent list
}

var directKeys = []directHelp{
	{keys: "alt+1-9", desc: "open the agent with that tab number", probe: "alt+1", inList: true},
	{keys: "alt+0", desc: "the agent list", probe: "alt+0"},
	{keys: "alt+w", desc: "the next agent waiting on you", probe: "alt+w"},
	{keys: "alt+g", desc: "all agents on one screen, on/off", probe: "alt+g"},
	{keys: "ctrl+pgdn/pgup", desc: "next / previous agent", probe: "ctrl+pgdown"},
	{keys: "click", desc: "a tab opens its agent; a pane or tile takes the keys"},
	{keys: "wheel", desc: "scroll back through the agent's history"},
}

// In the grid the slot ID is synthetic. Outside it, use the latest pane
// information even when help opens before the first frame has built slots.
func (pv *paneView) focusedAgentKeys() []input.ReservedKey {
	id := pv.focused()
	var info session.PaneInfo
	if pv.grid {
		slot, _ := pv.slot(id)
		info = slot.info
	} else {
		for _, p := range pv.info.Panes {
			if p.ID == id {
				info = p
				break
			}
		}
	}
	if info.Exited {
		return nil
	}
	var harness string
	if pv.harnessForPID != nil && info.Pid > 0 {
		harness = pv.harnessForPID(info.Pid)
	}
	return agents.ReservedForPane(harness, info.Command)
}

// Give shortcut conflicts a full line when the bindings still fit below.
// In two columns at 80x24 the action that would be lost can be cut off.
func (pv *paneView) helpLines() []string {
	rows := pv.helpEntries()
	height := pv.h - 4
	conflicts := pv.keymap.Conflicts(pv.focusedAgentKeys())
	if len(conflicts) == 0 {
		return flowHelp(rows, pv.w, height)
	}
	warnings := make([]helpRow, 0, len(conflicts))
	for _, conflict := range conflicts {
		warnings = append(warnings, helpRow{Keys: conflict.Key.Pretty(), Desc: "hv overrides " + conflict.Why})
	}
	body := flowHelp(rows, pv.w, height-len(warnings))
	if len(warnings)+len(body) > height {
		return flowHelp(append(warnings, rows...), pv.w, height)
	}
	top := alignHelp(warnings)
	for i, line := range top {
		top[i] = truncate(line, pv.w)
	}
	return append(top, body...)
}

// helpEntries lists the command-mode bindings and keys that need no prefix.
func (pv *paneView) helpEntries() []helpRow {
	rows := make([]helpRow, 0, 40)
	for _, r := range pv.keymap.HelpRows(input.ModeCommand) {
		rows = append(rows, helpRow{Keys: r.Keys, Desc: r.Desc})
	}
	rows = append(rows, helpRow{Desc: "without " + pv.keymap.Prefix.Pretty() + ":"})
	for _, d := range directKeys {
		rows = append(rows, helpRow{Keys: d.keys, Desc: d.desc})
	}
	rows = append(rows, helpRow{Keys: "r / enter", Desc: "in an agent that exited: restart it"})
	rows = append(rows, helpRow{Keys: "/ ? n N", Desc: "in scrollback: search, then next / previous match"})
	rows = append(rows, helpRow{Keys: "1-9 [ ] n r m x", Desc: "in workspaces: switch, step, new, rename, move, close"})
	if pv.float {
		rows = append(rows, helpRow{Desc: "in the overseer panel:"})
		rows = append(rows, overseerPanelKeys(pv.keymap.Prefix.Pretty())...)
	}
	return rows
}

// consoleHelpEntries is the agent list's `?`: its own table, then the no-prefix
// keys that also work here.
func consoleHelpEntries() []helpRow {
	rows := helpRows()
	rows = append(rows, helpRow{Desc: "from anywhere:"})
	for _, d := range directKeys {
		if d.inList {
			rows = append(rows, helpRow{Keys: d.keys, Desc: d.desc})
		}
	}
	rows = append(rows, helpRow{Desc: "in the overseer panel:"})
	rows = append(rows, overseerPanelKeys(input.DefaultPrefix)...)
	return rows
}

// alignHelp lays rows out as "keys  desc" with the keys column aligned. A row
// with no keys is a heading and is left as it is.
func alignHelp(rows []helpRow) []string {
	w := 0
	for _, r := range rows {
		w = max(w, displayWidth(r.Keys))
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.Keys == "" {
			out = append(out, r.Desc)
			continue
		}
		out = append(out, padRight(r.Keys, w)+"  "+r.Desc)
	}
	return out
}

// flowHelp fits help rows into width x height by running them down as many
// columns as the height needs, each column aligned on its own. One column was
// cut off at the bottom on an 80x24 terminal, which is where `?` is opened
// most. A column is never made narrower than helpColMin: past that rows are
// cut on the right, which still beats losing whole rows. Returns plain text,
// each line at most width cells.
func flowHelp(rows []helpRow, width, height int) []string {
	const helpColMin = 30
	height = max(height, 1)
	cols := max(1, (len(rows)+height-1)/height)
	for cols > 1 && width/cols < helpColMin {
		cols--
	}
	per := (len(rows) + cols - 1) / cols
	colW := width / cols
	columns := make([][]string, cols)
	for c := range columns {
		columns[c] = alignHelp(rows[min(c*per, len(rows)):min((c+1)*per, len(rows))])
	}
	// Each column as wide as its longest row when they all fit side by side:
	// equal halves cut a long row in one column while the other had room to
	// spare. Equal widths only when they do not fit.
	widths := make([]int, cols)
	total := 0
	for c, col := range columns {
		for _, l := range col {
			widths[c] = max(widths[c], displayWidth(l))
		}
		widths[c] += 2
		total += widths[c]
	}
	if total-2 > width {
		for c := range widths {
			widths[c] = colW
		}
	}
	out := make([]string, 0, per)
	for r := 0; r < per; r++ {
		var b strings.Builder
		left := 0
		for c := 0; c < cols; c++ {
			if r >= len(columns[c]) {
				break
			}
			if c < cols-1 {
				b.WriteString(padRight(truncate(columns[c][r], widths[c]-2), widths[c]))
			} else {
				b.WriteString(truncate(columns[c][r], width-left))
			}
			left += widths[c]
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	return out
}
