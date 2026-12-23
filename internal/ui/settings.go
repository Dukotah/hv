package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/overseer"
)

// The settings screen: `,` in the Console.
//
// A handful of switches that are worth changing without finding and editing a
// JSON file. Each one is written to the config file the moment it is flipped,
// so the Console, `hv new` and `hv open` all agree from then on.

type setting struct {
	name string
	help string
	get  func(config.Config) bool
	flip func(*config.Config)
	// value, when set, is shown instead of a tick box: a choice of several.
	value func(config.Config) string
}

var settings = []setting{
	{
		name: "Skip permission prompts",
		help: "New agents start with their own no-prompts flag (Claude Code --dangerously-skip-permissions, Codex --dangerously-bypass-approvals-and-sandbox, " +
			"Gemini --approval-mode=yolo, ...), so they run without stopping to ask. An agent with no such flag starts unchanged. " +
			"They can then edit files and run commands unasked: use it in folders you trust. Applies to agents started from now on.",
		get:  func(c config.Config) bool { return c.SkipPermissions },
		flip: func(c *config.Config) { c.SkipPermissions = !c.SkipPermissions },
	},
	{
		name: "Mouse",
		help: "Click tabs, rows and panes; wheel through history. While it is on, selecting text with the terminal itself needs shift held.",
		get:  func(c config.Config) bool { return !c.NoMouse },
		flip: func(c *config.Config) { c.NoMouse = !c.NoMouse },
	},
	{
		name: "Banner",
		help: "The hv wordmark at the top of this screen, in windows tall enough to spare the rows.",
		get:  func(c config.Config) bool { return !c.NoBanner },
		flip: func(c *config.Config) { c.NoBanner = !c.NoBanner },
	},
	// Notifications: the three rows below are the "notify" and
	// "notify_finished" keys (notify.go has the helpers).
	{
		name: "Desktop notifications",
		help: "A notification on your desktop when an agent starts waiting on you, even with hv closed: the daemon sends it then. " +
			"The agent open in front of you never notifies, and one agent notifies at most once in two minutes. $HV_NOTIFY overrides this.",
		get:  func(c config.Config) bool { return notifyHas(c, true) },
		flip: func(c *config.Config) { notifyFlip(c, true) },
	},
	{
		name: "Terminal bell",
		help: "Ring this terminal when an agent starts waiting on you, while the Console is open. Most terminals flash or badge the window instead of beeping.",
		get:  func(c config.Config) bool { return notifyHas(c, false) },
		flip: func(c *config.Config) { notifyFlip(c, false) },
	},
	{
		name: "Notify when an agent finishes",
		help: "Also notify when a working agent finishes its turn and is ready for the next task, not only when it asks you something.",
		get:  func(c config.Config) bool { return c.NotifiesFinished() },
		flip: func(c *config.Config) { v := !c.NotifiesFinished(); c.NotifyFinished = &v },
	},
	{
		name: "Overseer mode",
		help: "What `hv overseer`, the agent that looks after the others, may do unasked. watch: only look. cautious: ask you before every action. " +
			"semi: give tasks and start agents, ask before stopping one or answering its menus. auto: all of that unasked. Claude leaves permission prompts to you in every mode. " +
			"It never touches sessions you started. Applies to the next thing it tries.",
		value: func(c config.Config) string { m, _ := overseer.Parse(c.OverseerMode); return string(m) },
		flip:  func(c *config.Config) { m, _ := overseer.Parse(c.OverseerMode); c.OverseerMode = string(m.Next()) },
	},
}

func (m *model) openSettings() {
	m.mode = modeSettings
	m.setIdx = 0
	m.status = ""
	// The daemon sends while no Console is open: show its last failure too.
	if m.notifier.failed == "" && m.notifier.health != nil && m.notifier.health.Path != "" {
		if st, ok := notify.ReadStatus(m.notifier.health.Path); ok {
			m.notifier.failed = st.Error
		}
	}
}

// toggleSetting flips one switch, saves it, and applies it to this Console.
func (m *model) toggleSetting(i int) {
	if i < 0 || i >= len(settings) {
		return
	}
	// Re-read first: the file is the user's, and another hv may have changed it.
	if fresh, err := config.LoadFile(); err == nil {
		m.cfg = fresh
	}
	settings[i].flip(&m.cfg)
	if err := config.Save(m.cfg); err != nil {
		m.status = "could not save settings: " + err.Error()
	} else {
		m.status = ""
	}
	m.applyConfig()
}

// applyConfig makes the running Console match the config.
func (m *model) applyConfig() {
	defaultPaneCommand = m.effectiveConfig().PaneCommand()
}

func (m *model) handleSettingsKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "ctrl+c":
		return m, tea.Quit
	case "esc", "q", ",", "left":
		m.mode = modeList
	case "up", "k":
		if m.setIdx > 0 {
			m.setIdx--
		}
	case "down", "j":
		if m.setIdx < len(settings)-1 {
			m.setIdx++
		}
	case "enter", "space", " ", "right":
		m.toggleSetting(m.setIdx)
	}
	return m, nil
}

// settingsRowY is the first setting's line within the body.
const settingsRowY = 2

func (m *model) renderSettings(width, height int) string {
	out := []string{styTitle.Render(truncate("settings", width)), ""}
	for i, s := range settings {
		box, name := "[ ]", s.name
		switch {
		case s.value != nil:
			box, name = " ◆ ", s.name+": "+s.value(m.cfg)
		case s.get(m.cfg):
			box = "[x]"
		}
		cursor := "  "
		if i == m.setIdx {
			cursor = "▶ "
		}
		text := truncate(fmt.Sprintf("%s %s", box, name), width-2)
		if i == m.setIdx {
			out = append(out, styCursor.Render(cursor)+styText.Bold(true).Render(text))
		} else {
			out = append(out, cursor+styText.Render(text))
		}
	}
	out = append(out, "")
	for _, l := range wrapPlain(settings[m.setIdx].help, min(width, 78)) {
		out = append(out, styDim.Render(l))
	}
	if m.notifier.failed != "" && notifyHas(m.effectiveConfig(), true) {
		out = append(out, "", styText.Render(truncate("! last desktop notification failed: "+m.notifier.failed, width)))
	}
	out = append(out, "", styDim.Render(truncate("new agents run: "+strings.Join(defaultPaneCommand, " "), width)))
	if path, err := config.Path(); err == nil {
		out = append(out, styDim.Render(truncate("saved in: "+path, width)))
	}
	for len(out) < height-1 {
		out = append(out, "")
	}
	out = append(out, styDim.Render(truncate("↑/↓ move · enter or click to switch · esc back", width)))
	return lines(out, height)
}
