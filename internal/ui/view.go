package ui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/usage"
)

// bucketOrder is rank's documented significance order, repeated here only so the
// renderer can group without re-sorting. It must match rank.Inbox; if it ever
// drifts, rank wins.
var bucketOrder = []rank.Bucket{
	rank.BucketBlocked,
	rank.BucketDone,
	rank.BucketWorking,
	rank.BucketUnknown,
	rank.BucketAside,
}

// Below this, there is no layout worth drawing: the gutter alone is 7 cells and
// the shortest honest row needs a name and a reason. Rather than render mush, the
// console says what it needs (renderCramped). These are deliberately small — a
// 34x6 terminal still gets a usable answer.
const (
	minWidth  = 34
	minHeight = 6
	// Below previewWidthFloor the detail pane is dropped instead of squeezed.
	previewWidthFloor = 90
)

// The palette carries the entire "who needs me?" answer. Blocked is the only loud
// thing on the screen: saturated amber, bold, with a solid left bar and an
// inverse-video band. Working is deliberately faint grey — it is information the
// user is meant to skip over. If everything were legible-equal, the console would
// be a list, not an inbox.
//
// Colour is never the ONLY carrier (roadmap note 1e). lipgloss/v2 degrades
// truecolor through bubbletea's colorprofile writer — on a 16-colour terminal the
// amber becomes plain yellow, and under NO_COLOR the styling disappears entirely.
// So the hierarchy is also glyph-level and it survives both: blocked rows carry a
// "!" alarm cell and a ▌ bar, finished rows a ✓, working rows nothing at all. Strip
// every escape from a frame and the Inbox is still the loudest thing in it, which
// is what TestBlockedIsLoudWithoutColour asserts.
var (
	colBlocked = lipgloss.Color("#ffb000")
	colDone    = lipgloss.Color("#7bd88f")
	colWorking = lipgloss.Color("#6c7086")
	colUnknown = lipgloss.Color("#b48ead")
	colDim     = lipgloss.Color("#585b70")
	colText    = lipgloss.Color("#cdd6f4")
	colErr     = lipgloss.Color("#f38ba8")
	colAccent  = lipgloss.Color("#89b4fa")
	colInk     = lipgloss.Color("#11111b") // text drawn ON the amber band

	styTitle   = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	styDim     = lipgloss.NewStyle().Foreground(colDim)
	styText    = lipgloss.NewStyle().Foreground(colText)
	styErr     = lipgloss.NewStyle().Foreground(colErr).Bold(true)
	styBlocked = lipgloss.NewStyle().Foreground(colBlocked).Bold(true)
	styDone    = lipgloss.NewStyle().Foreground(colDone)
	styWorking = lipgloss.NewStyle().Foreground(colWorking).Faint(true)
	styUnknown = lipgloss.NewStyle().Foreground(colUnknown)
	styCursor  = lipgloss.NewStyle().Foreground(colAccent).Bold(true)

	// styBand is the blocked section header and the blocked alarm cell: amber
	// background, dark ink, bold. The one piece of inverse video on the screen.
	styBand = lipgloss.NewStyle().Foreground(colInk).Background(colBlocked).Bold(true)
)

func bucketStyle(b rank.Bucket) lipgloss.Style {
	switch b {
	case rank.BucketBlocked:
		return styBlocked
	case rank.BucketDone:
		return styDone
	case rank.BucketWorking:
		return styWorking
	default:
		return styUnknown
	}
}

// flagGlyph is the three-cell alarm column: the glyph-level half of the
// hierarchy, so blocked still shouts with colour turned off.
func flagGlyph(b rank.Bucket) string {
	switch b {
	case rank.BucketBlocked:
		return " ! "
	case rank.BucketDone:
		return " ✓ "
	case rank.BucketUnknown:
		return " ? "
	default:
		return "   "
	}
}

func renderFlag(b rank.Bucket) string {
	g := flagGlyph(b)
	if b == rank.BucketBlocked {
		return styBand.Render(g)
	}
	if b == rank.BucketWorking {
		return g
	}
	return bucketStyle(b).Render(g)
}

// line is one rendered row of the list column. rowIdx is the index into the
// visible item slice, or -1 for a section header, so the scroll window can keep
// the focused ROW on screen while headers come along for the ride.
type line struct {
	text   string
	rowIdx int
}

func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	// hv is a mouse program: tabs, rows and panes are all clickable, and the
	// wheel scrolls an agent's history. The price is the usual one for a
	// multiplexer — the terminal's own text selection needs shift held.
	if !m.cfg.NoMouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

func (m *model) render() string {
	// The pane view owns the whole frame when it is up: it paints absolute
	// rectangles from internal/layout, so there is no header or footer to
	// join it to. Its own last row is the status bar.
	if m.mode == modePanes && m.panes != nil {
		m.panes.tabs = m.buildTabs()
		if out := m.panes.render(); out != "" {
			return out
		}
		// Degrade rather than blank: an empty frame from the pane view means a
		// zero viewport, and the Inbox is a better thing to show than nothing.
		m.mode = modeList
	}
	out := m.renderInbox()
	// The overseer panel floats over the Inbox, which is drawn whole under it
	// and keeps updating around it (overseer.go, float.go).
	if r, ok := m.overseerRect(); ok {
		out = overlay(out, m.width, m.height, m.renderOverseer(r), r)
	}
	return out
}

// renderInbox is the Inbox screen: the list, or whichever of its own screens
// (help, settings, the project picker) is up.
func (m *model) renderInbox() string {
	width, height := m.width, m.height
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	if width < minWidth || height < minHeight {
		return m.renderCramped(width, height)
	}

	header := m.renderHeader(width)
	if b := renderBanner(width, height); b != "" && !m.cfg.NoBanner {
		header = b + "\n" + header
	}
	if offer := m.renderLost(width); offer != "" && m.mode == modeList {
		header += "\n" + offer
	}
	m.listTop = lipgloss.Height(header)
	footer := m.renderFooter(width)
	bodyHeight := height - lipgloss.Height(header) - lipgloss.Height(footer)
	if bodyHeight < 1 {
		bodyHeight = 1
	}

	if m.mode == modeHelp {
		return strings.Join([]string{header, m.renderHelp(width, bodyHeight), footer}, "\n")
	}
	if m.mode == modeProjects {
		return strings.Join([]string{header, m.renderProjects(width, bodyHeight), footer}, "\n")
	}
	if m.mode == modeSettings {
		return strings.Join([]string{header, m.renderSettings(width, bodyHeight), footer}, "\n")
	}

	// Nothing to list is a state of its own, and it gets the whole body to
	// explain itself in rather than one grey line in a column.
	if len(m.visible()) == 0 {
		return strings.Join([]string{header, m.renderEmpty(width, bodyHeight), footer}, "\n")
	}

	// Narrow terminals drop the preview rather than squeeze both into mush.
	listWidth, previewWidth := width, 0
	if width >= previewWidthFloor {
		previewWidth = width / 2
		if previewWidth > 70 {
			previewWidth = 70
		}
		listWidth = width - previewWidth - 3
	}

	list := m.renderList(listWidth, bodyHeight)
	body := list
	if previewWidth > 0 {
		gutter := strings.TrimRight(strings.Repeat(styDim.Render(" │ ")+"\n", bodyHeight), "\n")
		body = lipgloss.JoinHorizontal(lipgloss.Top, list, gutter, m.renderPreview(previewWidth, bodyHeight))
	}
	return strings.Join([]string{header, body, footer}, "\n")
}

// renderCramped is the too-small-terminal screen. It never renders blank and it
// never crashes: it keeps the one number that matters (how many agents are
// waiting) and says exactly what it needs to draw the real thing.
func (m *model) renderCramped(width, height int) string {
	counts := countsLine(m.counts)
	want := []string{
		styTitle.Render(truncate("hv", width)),
		styBlocked.Render(truncate(counts, width)),
		styDim.Render(truncate(fmt.Sprintf("want %dx%d, have %dx%d", minWidth, minHeight, m.width, m.height), width)),
		styDim.Render(truncate("widen the window, or run hv -once", width)),
	}
	return lines(want, height)
}

func (m *model) renderHeader(width int) string {
	right := styDim.Render(truncate(m.freshness(), width/2))
	room := width - 2 - lipgloss.Width(right) - 1
	left := styTitle.Render(truncate("hv", width)) +
		styDim.Render(truncate(" · console", room))
	// The overseer's marker, when its panel is not on screen and it has
	// something for the user (overseer.go). After "console", so a narrow
	// header loses the marker before it loses which screen this is.
	if hint, st := m.overseerHint(); hint != "" {
		if rest := room - displayWidth(" · console"); rest > 8 {
			left += st.Render(truncate(" · "+hint, rest))
		}
	}
	return pad(left, right, width)
}

func (m *model) freshness() string {
	if m.lastOK.IsZero() {
		return "scanning..."
	}
	age := time.Since(m.lastOK).Round(time.Second)
	if age < 2*m.poll {
		return "live"
	}
	return fmt.Sprintf("stale %s", age)
}

// renderEmpty explains an empty list. There are four different reasons the list
// can be empty and they want four different sentences — "no agent sessions found"
// covers all of them and tells the user nothing about which one they are in.
//
// Each case is one headline plus detail; the headline is readable (not dim),
// because an empty screen whose only text is grey reads as broken.
func (m *model) renderEmpty(width, height int) string {
	head, detail := m.emptyReason()

	out := make([]string, 0, height)
	out = append(out, "")
	for _, l := range wrapPlain(head, width) {
		out = append(out, styText.Render(l))
	}
	for _, d := range detail {
		out = append(out, "")
		// A detail may hold several lines that belong together (firstRun's
		// two keys); each is wrapped on its own.
		for _, part := range strings.Split(d, "\n") {
			for _, l := range wrapPlain(part, width) {
				out = append(out, styDim.Render(l))
			}
		}
	}
	return lines(out, height)
}

// emptyReason returns the headline and the follow-up lines for an empty list.
// Pure, so every branch is table-testable.
func (m *model) emptyReason() (string, []string) {
	hidden := len(m.items)
	switch {
	case m.filter != "":
		d := []string{"press esc to clear the filter."}
		if hidden > 0 {
			d = []string{fmt.Sprintf("%d agent(s) are hidden by it. press esc to clear the filter.", hidden)}
		}
		return "nothing matches /" + m.filter, d

	case m.scanErr != nil:
		// Every source failed AND we have never had a good list: this is the
		// degraded state, not an idle fleet, and saying "no sessions" here would
		// be a lie.
		return "discovery failed, so hv cannot tell you anything.", []string{
			m.scanErr.Error(),
			"hv asks Claude Code and the process list which agents are running.",
			"check that your agent CLI (for example `claude`) is on your PATH,",
			"and, for Claude Code, that `claude agents --json --all` prints something.",
			"ctrl+r retries. q quits.",
		}

	case m.lastOK.IsZero():
		return "looking for agents...", []string{
			"hv is checking which agents are running on this machine.",
		}

	default:
		return firstRun(m.agentsOnPath(), m.ownsPanes())
	}
}

func (m *model) renderList(width, height int) string {
	items := m.visible()
	ls := m.listLines(items, width)
	focusIdx, _ := resolveFocus(items, m.focusID)
	ls = scrollWindow(ls, focusIdx, height)
	// Remembered for the mouse: which row each drawn line is.
	m.listW = width
	m.listHit = m.listHit[:0]
	for _, l := range ls {
		m.listHit = append(m.listHit, l.rowIdx)
	}

	out := make([]string, 0, height)
	for _, l := range ls {
		out = append(out, l.text)
	}
	// block, not lines: this column is joined horizontally against the gutter and
	// the detail pane, and lipgloss pads a joined block to the width of its own
	// widest line, not to the width it was budgeted. A list of short rows would
	// therefore drag the divider left — and move it again on the next poll, when
	// a row's reason text changes length. Padding to the budget pins it.
	return block(out, width, height)
}

// listLines builds every line of the list, headers included.
func (m *model) listLines(items []rank.Item, width int) []line {
	marks := jumpMarks(items)
	markOf := make(map[string]int, len(marks))
	for i, id := range marks {
		markOf[id] = i + 1
	}
	_, focusID := resolveFocus(items, m.focusID)

	// Section counts come from the rows actually drawn, not from the whole-fleet
	// tally: a header that says (3) above one visible row is a header that lies
	// while a filter is on. The footer keeps the fleet-wide counts, because that
	// summary must not shrink just because the user typed into the filter box.
	shown := rank.Counts(items)

	out := make([]line, 0, len(items)+len(bucketOrder))
	last := rank.Bucket("")
	for i, it := range items {
		if m.grouped && it.Bucket != last {
			out = append(out, line{text: renderSection(it.Bucket, shown[it.Bucket], width), rowIdx: -1})
			last = it.Bucket
		}
		out = append(out, line{text: m.renderRow(it, width, it.Session.ID == focusID, markOf[it.Session.ID]), rowIdx: i})
	}
	return out
}

// renderSection is where the Inbox gets its headline. The blocked header is a
// full-width inverse-video band — the single loudest element on the screen, and
// the thing a cold glance lands on. Every other bucket is a dim one-liner,
// because a screen where four headers compete has no headline at all.
func renderSection(b rank.Bucket, n, width int) string {
	label := strings.ToUpper(string(b))
	if b == rank.BucketDone {
		// The bucket holds agents that are idle, not only ones that completed
		// something: a fresh agent nobody has asked anything is in it too.
		label = "READY FOR YOU"
	}
	if b == rank.BucketBlocked {
		head := truncate(fmt.Sprintf("▌ %s (%d) ", label, n), width)
		return styBand.Render(padRight(head, width))
	}
	return styDim.Render(truncate(fmt.Sprintf("  %s (%d)", label, n), width))
}

// gutterWidth is cursor(2) + flag(3) + mark(2): the fixed left columns every row
// pays for before any text is drawn.
const gutterWidth = 7

// renderRow is the glance test. Blocked rows get the inverse alarm cell, the bar,
// the bold colour; working rows are faint and carry no marker at all.
//
// The column model replaces the old three-fixed-fractions budget (roadmap note
// 1c): name flexes between a floor and a ceiling, meta is fixed because its
// content is, and `why` takes the slack. When there is no slack left, `why` is
// dropped and its space goes to the name — the session's identity outranks the
// reason once there is only room for one of them.
func (m *model) renderRow(it rank.Item, width int, focused bool, mark int) string {
	s := it.Session
	sty := bucketStyle(it.Bucket)

	cursor := "  "
	if focused {
		cursor = styCursor.Render("▶ ")
	}
	markStr := "  "
	if mark > 0 {
		markStr = styDim.Render(fmt.Sprintf("%d ", mark))
	}

	name := m.label(s)
	kind := kindShort(s)
	if _, mine := m.ownedSession(s); mine {
		kind = "hv"
	}
	meta := fmt.Sprintf("%s · %s", kind, elapsed(s, time.Now()))
	why := it.Why
	if why == "" {
		why = string(s.State)
	}

	nameW, metaW, whyW := rowColumns(width)
	name = withBranch(name, m.worktreeOf(s.CWD), nameW)
	body := padRight(withAgentLabel(name, s, nameW), nameW)
	if metaW > 0 {
		body += " " + padRight(truncate(meta, metaW), metaW)
	}
	if whyW > 0 {
		body += " " + truncate(why, whyW)
	}
	// Pad the whole body to the row budget, so every row is exactly `width` cells
	// whatever its reason text says. The row is one column of a horizontal join
	// (see renderList) and a short row would otherwise decide where the divider
	// sits.
	if rest := width - gutterWidth; rest > 0 {
		body = padRight(body, rest)
	}
	return cursor + renderFlag(it.Bucket) + markStr + sty.Render(body)
}

// rowColumns budgets the text columns of a row against the real terminal width.
// Returns 0 for a column there is no room for, so the row degrades by dropping
// columns rather than by overflowing.
//
//	metaCol is "term · 22h34m" at its longest (13); a narrower column cut the
//	age of every agent older than ten hours to "22h3…".
//	nameFloor is short enough to still identify a project directory.
func rowColumns(width int) (nameW, metaW, whyW int) {
	const (
		metaCol   = 13
		nameFloor = 10
		nameCeil  = 40
		whyFloor  = 8
	)
	rest := width - gutterWidth
	if rest < 1 {
		return 1, 0, 0
	}
	if rest <= nameFloor {
		return rest, 0, 0
	}

	// Name takes a third, clamped; it never eats so much that `why` cannot exist.
	nameW = rest / 3
	if nameW < nameFloor {
		nameW = nameFloor
	}
	if nameW > nameCeil {
		nameW = nameCeil
	}

	if rest-nameW-1 >= metaCol+1+whyFloor {
		metaW = metaCol
	} else if rest-nameW-1 >= metaCol {
		// Room for meta but not for a reason: keep the column that says how long
		// this has been like this, drop the reason.
		return nameW, metaCol, 0
	} else {
		// Only room for a name: give it everything.
		return rest, 0, 0
	}

	whyW = rest - nameW - metaW - 2
	if whyW < whyFloor {
		whyW = whyFloor
	}
	return nameW, metaW, whyW
}

func kindShort(s fleet.Session) string {
	switch s.Kind {
	case fleet.KindBackground:
		return "bg"
	case fleet.KindInteractive:
		if s.TmuxTarget != "" {
			return "tmux"
		}
		return "term"
	default:
		return "?"
	}
}

// elapsed is "how long has this been like this": time in state when we know it,
// else uptime.
func elapsed(s fleet.Session, now time.Time) string {
	t := s.LastChange
	if t.IsZero() {
		t = s.StartedAt
	}
	if t.IsZero() {
		return "-"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	if s.ChangeAtLeast {
		// "At least": already in this state when hv first saw it. One unit, so
		// the mark fits the column.
		switch {
		case d < time.Minute:
			return fmt.Sprintf("%ds+", int(d.Seconds()))
		case d < time.Hour:
			return fmt.Sprintf("%dm+", int(d.Minutes()))
		case d < 24*time.Hour:
			return fmt.Sprintf("%dh+", int(d.Hours()))
		default:
			return fmt.Sprintf("%dd+", int(d.Hours())/24)
		}
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// renderPreview is the detail view, and it is where the FULL session name lives.
// The list column ellipsises a 140-character `claude --bg "<prompt>"` name because
// it has to; this pane wraps it, so the name is truncated for layout and never
// lost.
func (m *model) renderPreview(width, height int) string {
	it, ok := focusedItem(m.visible(), m.focusID)
	if !ok {
		return block(nil, width, height)
	}
	s := it.Session

	head := make([]string, 0, 8)
	for _, l := range wrapLimit(m.label(s), width, 3) {
		head = append(head, styTitle.Render(l))
	}
	for _, l := range wrapLimit(s.CWD, width, 2) {
		head = append(head, styDim.Render(l))
	}
	if w := m.worktreeOf(s.CWD); w != nil {
		head = append(head, styDim.Render(truncate("worktree "+w.Name+" · branch "+w.Branch, width)))
	}
	idLine := fmt.Sprintf("%s · %s", s.ID, s.State)
	if s.Kind != "" {
		// A pane hv owns has no kind; an empty field between two dots reads as a bug.
		idLine = fmt.Sprintf("%s · %s · %s", s.ID, s.Kind, s.State)
	}
	head = append(head, styDim.Render(truncate(idLine, width)))
	if it.Why != "" {
		for _, l := range wrapLimit(it.Why, width, 2) {
			head = append(head, bucketStyle(it.Bucket).Render(l))
		}
	}
	head = append(head, m.usageLines(s.ID, width)...)
	head = append(head, "")
	head = append(head, m.answerLines(it, width)...)

	var bodyLines []string
	_, mine := m.ownedSession(s)
	switch {
	case mine:
		bodyLines = wrapPlain("Running in hv. Press enter to open it; "+
			"alt+0 (or ctrl+] then w) brings you back here and leaves it running.", width)
		for i := range bodyLines {
			bodyLines[i] = styText.Render(bodyLines[i])
		}
	case s.Kind != fleet.KindBackground:
		msg := "Running in another terminal window. hv can see its state but cannot show or type into it."
		if s.TmuxTarget != "" {
			msg += " Press enter to jump to its tmux pane."
		} else {
			msg += " Agents you start from here (n) are ones hv can open."
		}
		bodyLines = wrapPlain(msg, width)
		for i := range bodyLines {
			bodyLines[i] = styDim.Render(bodyLines[i])
		}
	case m.logErr != nil:
		bodyLines = []string{styErr.Render(truncate("logs: "+m.logErr.Error(), width))}
	case strings.TrimSpace(m.logText) == "":
		bodyLines = []string{styDim.Render("(no output yet)")}
	default:
		raw := strings.Split(strings.TrimRight(m.logText, "\n"), "\n")
		room := height - len(head)
		if room < 1 {
			room = 1
		}
		if len(raw) > room {
			raw = raw[len(raw)-room:]
		}
		for _, l := range raw {
			bodyLines = append(bodyLines, styText.Render(truncate(strings.TrimRight(l, "\r"), width)))
		}
	}

	return block(append(head, bodyLines...), width, height)
}

// usageLines is what the chat has used, and a warning when it is making the
// same tool call over and over. Nothing when its usage could not be read.
func (m *model) usageLines(id string, width int) []string {
	u, ok := m.usage[id]
	if !ok {
		return nil
	}
	text := fmt.Sprintf("%s new tokens · %s written · %s in 5m",
		usage.Short(u.Tokens.New()), usage.Short(u.Tokens.Output), usage.Short(u.Recent))
	out := []string{styDim.Render(truncate(text, width))}
	if u.Repeats > 0 {
		warn := fmt.Sprintf("may be stuck: same %s call %d times in a row", u.RepeatTool, u.Repeats)
		out = append(out, styErr.Render(truncate(warn, width)))
	}
	return out
}

// renderHelp is the `?` overlay. Every row comes from keys.go's `bindings`, the
// same slice mapKey resolves against, so the help cannot describe a key that does
// not work.
func (m *model) renderHelp(width, height int) string {
	out := []string{styTitle.Render(truncate("keys in the agent list", width)), ""}
	for _, l := range flowHelp(consoleHelpEntries(), width, height-4) {
		out = append(out, styText.Render(l))
	}
	out = append(out, "", styDim.Render(truncate("? or esc closes this", width)))
	return lines(out, height)
}

// renderFooter is the status bar: counts first, because that is the summary of
// the whole screen, then whatever the last action or scan had to say.
//
// The two halves are budgeted against the real width and the right half yields
// first — at 34 columns the counts alone fill the bar, and a status bar that
// overflows its width wraps and shoves the list off the screen.
func (m *model) renderFooter(width int) string {
	counts := countsLine(m.counts)
	// The right half may have whatever the counts leave, and never less than
	// half the row. It used to be capped at half outright, which cut the key
	// hint to "? al…" even on a 120-column terminal with a short count line.
	leftNeed := displayWidth(counts)
	if n := m.counts[rank.BucketBlocked]; n > 0 {
		leftNeed += displayWidth(fmt.Sprintf(" %d WAITING ", n)) + 1
	}
	rightMax := max(width/2, width-leftNeed-1)
	rightPlain, rightStyle := m.footerRightFit(rightMax)
	rightPlain = truncate(rightPlain, rightMax)
	budget := width - displayWidth(rightPlain) - 1
	if budget < minFooterLeft {
		// Not enough room for both. The counts are the summary of the whole
		// screen; the hint is a convenience. The hint goes.
		rightPlain, budget = "", width
	}

	var left string
	if n := m.counts[rank.BucketBlocked]; n > 0 {
		// The badge repeats the Inbox count in inverse video, so the answer to
		// "is anything waiting on me?" is on screen even when the list is
		// scrolled past the blocked section.
		badge := fmt.Sprintf(" %d WAITING ", n)
		if w := displayWidth(badge); w <= budget {
			left = styBand.Render(badge) + styDim.Render(truncate(" "+counts, budget-w))
		} else {
			left = styBand.Render(truncate(badge, budget))
		}
	} else {
		left = styText.Render(truncate(counts, budget))
	}

	var right string
	if rightPlain != "" {
		right = rightStyle.Render(rightPlain)
	}
	return pad(left, right, width)
}

// statusFit is a status line with a shorter wording for a narrow footer.
type statusFit struct{ long, short string }

// minFooterLeft is the narrowest left half worth keeping: "2 waiting" and a
// little more.
const minFooterLeft = 12

// footerRight is the right half of the status bar as PLAIN text plus the style to
// render it in. Plain, because the caller has to measure and cut it, and cutting
// a styled string slices through escapes (roadmap note 1f).
func (m *model) footerRight() (string, lipgloss.Style) { return m.footerRightFit(1 << 20) }

// footerRightFit is footerRight with the key hint fitted to width cells.
func (m *model) footerRightFit(width int) (string, lipgloss.Style) {
	switch {
	case m.mode == modeFilter:
		return "/" + m.filter + "█", styTitle
	case m.mode == modePrompt:
		// The label is a method because the box means different things in the
		// two modes and must say which (newsession.go, decision 1).
		return m.promptLabel() + m.prompt + "█", styTitle
	case m.mode == modeAnswer:
		// Before a scan error: this names the agent the next key types into.
		return m.answerPrompt(), styTitle
	case m.scanErr != nil:
		return m.scanErr.Error(), styErr
	case m.mode == modeList && m.ovFooterOK():
		s, st, _ := m.overseerFooter()
		return s, st
	case m.status != "":
		if displayWidth(m.status) > width && m.statusShort.long == m.status && m.statusShort.short != "" {
			return m.statusShort.short, styDim
		}
		return m.status, styDim
	default:
		waiting := m.counts[rank.BucketBlocked] > 0
		if m.filter != "" {
			lead := "/" + m.filter + " · esc clears · "
			return lead + hintFit(width-displayWidth(lead), waiting), styDim
		}
		return hintFit(width, waiting), styDim
	}
}

// countsLine is the "2 waiting · 1 finished · 4 working" summary. Zero buckets
// are omitted, except that an empty fleet still says something.
func countsLine(counts map[rank.Bucket]int) string {
	labels := map[rank.Bucket]string{
		rank.BucketBlocked: "waiting",
		rank.BucketDone:    "ready",
		rank.BucketWorking: "working",
		rank.BucketUnknown: "unknown",
		rank.BucketAside:   "set aside",
	}
	parts := make([]string, 0, len(bucketOrder))
	for _, b := range bucketOrder {
		if n := counts[b]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, labels[b]))
		}
	}
	if len(parts) == 0 {
		return "nothing running"
	}
	return strings.Join(parts, " · ")
}

// scrollWindow returns at most height lines, keeping the line whose rowIdx is
// focusIdx inside the window. Headers scroll with their rows.
func scrollWindow(ls []line, focusIdx, height int) []line {
	if height <= 0 || len(ls) <= height {
		return ls
	}
	focusLine := 0
	for i, l := range ls {
		if l.rowIdx == focusIdx {
			focusLine = i
			break
		}
	}
	start := focusLine - height/2
	if start < 0 {
		start = 0
	}
	if start > len(ls)-height {
		start = len(ls) - height
	}
	return ls[start : start+height]
}

// --- small string helpers ---

// pad puts left and right on one line of the given width, right-aligned, using
// display width so styled strings line up.
func pad(left, right string, width int) string {
	// Nothing to right-align against: return left untouched. The old version
	// always inserted at least one space, so a left half that already filled the
	// width came back one cell too wide — and a status bar wider than the
	// terminal wraps and shoves the list off the bottom of the screen.
	if right == "" {
		return left
	}
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + right
}

// lines fits in to exactly height lines: truncated if too many, blank-padded if
// too few. Entries must already be truncated to width by the caller — they may
// carry style escapes, and cutting a styled string here would slice through an
// ANSI sequence and spray the escape across the terminal (roadmap note 1f).
// block is lines() for a column of a horizontal join: exactly height lines, each
// padded out to exactly width cells. Padding is appended OUTSIDE the styled
// string (padRight measures cells and only ever appends spaces), so it cannot
// land inside an escape sequence.
func block(in []string, width, height int) string {
	if height < 1 {
		height = 1
	}
	out := make([]string, 0, height)
	for _, l := range in {
		out = append(out, padRight(l, width))
	}
	if len(out) > height {
		out = out[:height]
	}
	blank := padRight("", width)
	for len(out) < height {
		out = append(out, blank)
	}
	return strings.Join(out, "\n")
}

func lines(in []string, height int) string {
	if height < 1 {
		height = 1
	}
	out := make([]string, 0, height)
	out = append(out, in...)
	if len(out) > height {
		out = out[:height]
	}
	for len(out) < height {
		out = append(out, "")
	}
	return strings.Join(out, "\n")
}

// Truncate ellipsises s to w display cells, on a rune boundary and accounting for
// wide characters. It is exported so cmd/hv's -once output shares the console's
// tested implementation rather than growing a second one that can diverge: both
// have to survive `claude --bg` naming a session after its entire prompt.
func Truncate(s string, w int) string { return truncate(s, w) }
