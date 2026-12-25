package ui

import "strings"

// Key handling is ONE declarative table, and both the key handler and the `?`
// help view read it.
//
// That is the point of the rewrite: help text maintained next to a switch
// statement drifts the first time a binding changes, and a help screen that lies
// about the keys is worse than no help screen. mapKey resolves a press by walking
// `bindings`; helpRows renders the same slice. There is no second list to
// forget. TestHelpCoversEveryBinding asserts the one list stays whole.
//
// mapKey stays pure — it takes what a tea.KeyPressMsg carries (its String() form
// and its printable Text) plus the current mode, and returns an intent. No
// terminal, no bubbletea, in the mapping layer.
//
// There is deliberately NO modal vim layer (ui.go brief item 4). There are four
// modes, and two of them are "a text box is open".

type mode int

const (
	modeList   mode = iota // normal navigation
	modeFilter             // "/" fuzzy filter is being typed
	modePrompt             // "n" new-session prompt is being typed
	modeHelp               // "?" help overlay is up
	// modePanes is Phase 2e: the Console is rendering hv's own panes and the
	// keyboard belongs to the agent inside the focused one.
	//
	// It is deliberately absent from every modeSet below, inAll included. A
	// binding this table could resolve in modePanes would be a key the agent
	// cannot see, and `q` quitting hv out from under a running agent is the
	// exact failure internal/input's passthrough default exists to prevent.
	// model.Update routes a key press to the pane view BEFORE mapKey, so
	// nothing in this file is reachable while a pane has focus; hv's own
	// keyboard there lives behind the prefix, in internal/input's table.
	modePanes
	// modeProjects is the project picker (`o`): a text box over a list, like
	// the filter, but of repositories rather than running sessions.
	modeProjects
	// modeSettings is the settings screen (`,`). Like modePanes it has no bit
	// in the table: it reads its few keys itself (settings.go).
	modeSettings
	// modeAnswer is the one key after `p`: the option's number to type into a
	// waiting agent, or anything else to type nothing (answer.go).
	modeAnswer
)

// modeSet is which modes a binding is live in. Bitmask over mode, so a binding
// declares its scope instead of being buried under a case label.
type modeSet uint16

const (
	inList   modeSet = 1 << modeList
	inFilter modeSet = 1 << modeFilter
	inPrompt modeSet = 1 << modePrompt
	inHelp   modeSet = 1 << modeHelp
	// inProjects is spelled out rather than shifted in line with the others
	// because modePanes sits between: it has no bit here on purpose.
	inProjects modeSet = 1 << modeProjects
	inAnswer   modeSet = 1 << modeAnswer

	inText = inFilter | inPrompt | inProjects
	inAll  = inList | inFilter | inPrompt | inHelp | inProjects | inAnswer
)

func (s modeSet) has(m mode) bool { return s&(1<<m) != 0 }

// action is a UI intent. Strings, not ints, so test failures read.
type action string

const (
	actNone     action = ""
	actQuit     action = "quit"
	actUp       action = "up"
	actDown     action = "down"
	actTop      action = "top"
	actBottom   action = "bottom"
	actActivate action = "activate" // enter: attach (background) or jump (tmux)
	actWaiting  action = "waiting"  // open the next agent that is waiting on you
	actNew      action = "new"
	actProjects action = "projects" // open the project picker
	actSettings action = "settings" // open the settings screen
	actGrid     action = "grid"     // every agent on one screen
	actStop     action = "stop"
	actRespawn  action = "respawn"
	actRestore  action = "restore"
	actForget   action = "forget"
	actFilter   action = "filter"      // open the filter box
	actGroup    action = "group"       // toggle bucket grouping
	actHelp     action = "help"        // toggle help overlay
	actRefresh  action = "refresh"     // force a re-scan now
	actMark     action = "mark"        // jump to numeric mark, see keyCmd.Mark
	actClear    action = "clearfilter" // drop an active filter
	actAnswer   action = "answer"      // answer the focused waiting agent's menu
	actPick     action = "answer.pick" // the option number, after actAnswer
	actAck      action = "ack"         // set aside until its state changes
	actSnooze   action = "snooze"      // set aside for snoozeShort
	// actSnoozeLong sets aside for snoozeLong.
	actSnoozeLong action = "snooze.long"
	// actOverseer opens or closes the overseer panel (overseer.go);
	// actOverseerFocus gives the open panel the keys.
	actOverseer      action = "overseer"
	actOverseerFocus action = "overseer.focus"

	// Text-box intents, shared by modeFilter and modePrompt.
	actTextRune      action = "text.rune"
	actTextBackspace action = "text.backspace"
	actTextAccept    action = "text.accept"
	actTextCancel    action = "text.cancel"
)

// keyCmd is the mapped intent. Mark is set only for actMark and actPick; Text
// only for actTextRune.
type keyCmd struct {
	Action action
	Mark   int
	Text   string
}

// binding is one row of the keymap and one row of the help view.
//
// desc == "" means "do not list this in help": used for the global ctrl+c escape
// hatch (listed on the q binding instead) and for the text-box keys, which the
// help overlay cannot be reached from anyway.
type binding struct {
	keys  []string
	modes modeSet
	act   action
	mark  bool   // a 1-9 key: Mark is filled from the digit pressed
	label string // overrides the generated key column in help
	desc  string
}

// digitKeys is 1..9. maxMarks lives in focus.go and is the same 9; building the
// keys from it is what keeps the keymap and the mark table from disagreeing.
func digitKeys() []string {
	out := make([]string, 0, maxMarks)
	for d := 1; d <= maxMarks; d++ {
		out = append(out, string(rune('0'+d)))
	}
	return out
}

// bindings is resolved in order: first match wins. Order therefore encodes
// precedence, and the two precedence decisions that matter are at the top.
var bindings = []binding{
	// ctrl+c quits from every mode, including from behind the help overlay and
	// out of a half-typed filter. A TUI that can trap you is a bug.
	{keys: []string{"ctrl+c"}, modes: inAll, act: actQuit},

	// Text boxes own almost every key while they are open, which is why they are
	// resolved before the list bindings: "q" typed into the filter is a letter,
	// not a quit.
	{keys: []string{"esc"}, modes: inText, act: actTextCancel},
	{keys: []string{"enter"}, modes: inText, act: actTextAccept},
	{keys: []string{"backspace"}, modes: inText, act: actTextBackspace},
	// Arrows still navigate while filtering: narrow, then pick, without leaving
	// the box. The new-session prompt has nothing to navigate.
	{keys: []string{"up", "ctrl+p"}, modes: inFilter | inProjects, act: actUp},
	{keys: []string{"down", "ctrl+n"}, modes: inFilter | inProjects, act: actDown},

	// Help swallows everything except its own dismiss keys, so a stray "s" cannot
	// stop a session from behind the overlay.
	{keys: []string{"?", "esc", "enter", "q"}, modes: inHelp, act: actHelp},

	// The list.
	{keys: []string{"j", "down", "ctrl+n"}, modes: inList, act: actDown, desc: "move down"},
	{keys: []string{"k", "up", "ctrl+p"}, modes: inList, act: actUp, desc: "move up"},
	{keys: digitKeys(), modes: inList, act: actMark, mark: true,
		label: "1-9", desc: "jump to that row"},
	{keys: []string{"enter", "right"}, modes: inList, act: actActivate,
		desc: "open the agent"},
	// Two keys rather than one, because 1-9 above are row jumps: a digit alone
	// must never be able to answer an approval prompt. See answer.go.
	{keys: []string{"p"}, modes: inList, act: actAnswer,
		label: "p 1-9", desc: "answer a waiting agent's menu with that option"},
	{keys: digitKeys(), modes: inAnswer, act: actPick, mark: true},
	// The one question hv exists to answer, as one key: take me to whoever
	// needs me. alt+w does the same from inside an agent (tabs.go).
	{keys: []string{"w", "alt+w"}, modes: inList, act: actWaiting,
		desc: "the agent waiting on you longest"},
	// Set aside, never hidden: the row moves to the bottom and says why
	// (aside.go). The same key on a set-aside row puts it back.
	{keys: []string{"m"}, modes: inList, act: actAck,
		desc: "seen: set aside until it changes, or put back"},
	{keys: []string{"z"}, modes: inList, act: actSnooze,
		desc: "snooze 15 minutes, or put back"},
	{keys: []string{"Z", "shift+z"}, modes: inList, act: actSnoozeLong,
		label: "Z", desc: "snooze an hour, or put back"},
	// Two doors, one key, and the help has to name both: with a daemon this
	// starts a session hv OWNS and drops into its pane; without one it starts a
	// background agent hv can only watch. See newsession.go.
	{keys: []string{"n"}, modes: inList, act: actNew,
		desc: "new agent here (pane, else background)"},
	{keys: []string{"o"}, modes: inList, act: actProjects,
		desc: "pick a project, open its agent"},
	{keys: []string{"a", "alt+g"}, modes: inList, act: actGrid,
		desc: "all agents on one screen"},
	// The overseer, floated over this list rather than opened in place of it.
	// A backtick because `o` is taken and a letter reads as typing; see
	// overseer.go. In the panel every key but alt+0 and the prefix is the
	// overseer's, so the way back is listed with the panel's own keys.
	{keys: []string{"`"}, modes: inList, act: actOverseer,
		desc: "overseer panel beside the list: open/close"},
	{keys: []string{"tab"}, modes: inList, act: actOverseerFocus,
		desc: "keys to the open overseer panel"},
	{keys: []string{","}, modes: inList, act: actSettings,
		desc: "settings (prompts, mouse, banner)"},
	{keys: []string{"s"}, modes: inList, act: actStop, desc: "stop a background agent"},
	{keys: []string{"r"}, modes: inList, act: actRespawn, desc: "restart an agent that exited"},
	{keys: []string{"R", "shift+r"}, modes: inList, act: actRestore,
		label: "R", desc: "restore agents from last time (if any)"},
	{keys: []string{"X", "shift+x"}, modes: inList, act: actForget,
		label: "X", desc: "forget agents from last time (if any)"},
	{keys: []string{"/"}, modes: inList, act: actFilter, desc: "filter by name or folder"},
	{keys: []string{"esc"}, modes: inList, act: actClear, desc: "clear the filter"},
	{keys: []string{"g"}, modes: inList, act: actGroup, desc: "group by state on/off"},
	// NOTE: "g" is the grouping toggle, so home/end carry top/bottom rather than
	// a g-g chord, which would be the start of the modal layer Phase 1 refuses.
	{keys: []string{"home"}, modes: inList, act: actTop, desc: "first row"},
	{keys: []string{"end"}, modes: inList, act: actBottom, desc: "last row"},
	{keys: []string{"ctrl+r"}, modes: inList, act: actRefresh, desc: "look for agents again"},
	{keys: []string{"?"}, modes: inList, act: actHelp, desc: "this help"},
	{keys: []string{"q", "ctrl+c"}, modes: inList, act: actQuit, desc: "quit"},
}

// mapKey maps one key press to an intent.
//
// key is the key's String() form ("j", "enter", "ctrl+c", "up", ...). text is
// Key.Text, non-empty only for printable characters; it is what gets typed into a
// text box, so that shifted and non-US layouts work without a special case.
func mapKey(key, text string, m mode) keyCmd {
	for _, b := range bindings {
		if !b.modes.has(m) {
			continue
		}
		for _, k := range b.keys {
			if k != key {
				continue
			}
			if b.mark {
				return keyCmd{Action: b.act, Mark: int(key[0] - '0')}
			}
			return keyCmd{Action: b.act}
		}
	}
	// Anything printable that no binding claimed is text, when a box is open.
	// This is last so that modeList's single-letter commands win over it, and so
	// that typing "3" into the filter is a "3" rather than a jump mark.
	if (m == modeFilter || m == modePrompt || m == modeProjects) && text != "" {
		return keyCmd{Action: actTextRune, Text: text}
	}
	return keyCmd{Action: actNone}
}

// helpRow is one line of the `?` overlay.
type helpRow struct {
	Keys string
	Desc string
}

// prettyKey renders a key name the way a user reads it rather than the way
// bubbletea names it.
func prettyKey(k string) string {
	switch k {
	case "up":
		return "↑"
	case "down":
		return "↓"
	case "left":
		return "←"
	case "right":
		return "→"
	}
	return k
}

// helpRows is the help view, generated from `bindings`. Every listed binding is a
// real binding, because there is nowhere else for the list to come from.
func helpRows() []helpRow {
	out := make([]helpRow, 0, len(bindings))
	for _, b := range bindings {
		if b.desc == "" {
			continue
		}
		keys := b.label
		if keys == "" {
			parts := make([]string, 0, len(b.keys))
			for _, k := range b.keys {
				parts = append(parts, prettyKey(k))
			}
			keys = strings.Join(parts, " / ")
		}
		out = append(out, helpRow{Keys: keys, Desc: b.desc})
	}
	return out
}

// helpLines is helpRows laid out in two aligned columns, as plain text. The view
// truncates and styles it; this returns no escapes (roadmap note 1f).
func helpLines() []string {
	rows := helpRows()
	w := 0
	for _, r := range rows {
		if n := displayWidth(r.Keys); n > w {
			w = n
		}
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, padRight(r.Keys, w)+"   "+r.Desc)
	}
	return out
}

// hintLine is the footer's one-line reminder: the handful of bindings a new user
// needs, pulled from the same table so it cannot name a key that does not exist.
func hintLine() string { return hintFit(1<<20, true) }

// hintActs is the footer hint in display order; hintDrop is the order its
// entries give way when the row is short. `?` is never dropped: it is the one
// key that leads to all the others, and a hint cut to "? al…" (which is what an
// 80-column footer used to show) teaches nothing.
var (
	hintActs  = []action{actActivate, actWaiting, actProjects, actGrid, actOverseer, actSettings, actHelp, actQuit}
	hintDrop  = []action{actOverseer, actQuit, actSettings, actGrid, actActivate, actProjects, actWaiting}
	hintShort = map[action]string{
		actActivate: "open", actWaiting: "next waiting", actProjects: "projects", actGrid: "all at once",
		actSettings: "settings", actHelp: "all keys", actQuit: "quit", actOverseer: "overseer",
	}
)

// hintFit is the footer's reminder in at most width cells, dropping whole
// entries rather than cutting one in half. waiting says whether anything is
// waiting on the user; the key that goes to it is only worth its room then.
func hintFit(width int, waiting bool) string {
	acts := make([]action, 0, len(hintActs))
	for _, a := range hintActs {
		if a != actWaiting || waiting {
			acts = append(acts, a)
		}
	}
	for {
		parts := make([]string, 0, len(acts))
		for _, a := range acts {
			for _, b := range bindings {
				if b.act != a || !b.modes.has(modeList) || b.desc == "" {
					continue
				}
				parts = append(parts, prettyKey(b.keys[0])+" "+hintShort[a])
				break
			}
		}
		s := strings.Join(parts, " · ")
		if displayWidth(s) <= width {
			return s
		}
		dropped := false
		for _, d := range hintDrop {
			for i, a := range acts {
				if a == d {
					acts = append(acts[:i:i], acts[i+1:]...)
					dropped = true
					break
				}
			}
			if dropped {
				break
			}
		}
		if !dropped {
			return truncate(s, width)
		}
	}
}
