package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Input routing for the pane view.
//
// The rule from internal/input, restated because every line in this file
// obeys it: an agent pane gets FULL PASSTHROUGH. In ModePassthrough the keymap
// claims exactly one key — the prefix, ctrl+] — and passes everything else,
// modifiers included: ctrl+c reaches the agent, esc reaches the agent, q reaches
// the agent. hv's own keyboard lives in ModeCommand, which only the prefix can
// enter.
//
// Nothing here encodes a key. [input.Dispatcher.Key] hands a passed key to the
// backend's SendKey, and the BACKEND encodes it — that is [pane.KeyEvent]'s
// contract, and it is also why hv's Caps are not consulted on this path.
//
// Paste is the gate. A paste goes to Dispatcher.PasteText, which sanitises it
// and makes ONE call to the backend's Paste with the whole multi-line payload;
// the backend adds the ESC[200~/ESC[201~ markers only if the program enabled
// DECSET 2004. hv MUST NOT wrap the payload itself and MUST NOT write it with
// Manager.Write: either bypasses the sanitiser and re-opens the prompt
// injection with Enter attached, which is what
// TestGatePasteWithAnEmbeddedEndMarkerStaysUnsubmitted exists to prevent.

// paneKeyEvent converts a bubbletea key press into a [pane.KeyEvent].
//
// The conversion goes through [input.ParseChord] on bubbletea's own keystroke
// spelling rather than through a second name table: input owns the canonical key
// names (chord.go says so in as many words), and a second spelling of "pgdown"
// in one program is a bug waiting to be filed.
func paneKeyEvent(k tea.KeyPressMsg) pane.KeyEvent {
	c, err := input.ParseChord(k.Keystroke())
	if err != nil {
		// An unparseable keystroke still has text often enough to be worth
		// delivering: a dead-key composition or an exotic layout.
		if t := k.Key().Text; t != "" {
			return pane.KeyEvent{Text: t, Press: true}
		}
		return pane.KeyEvent{Press: true}
	}
	ev := c.Event()
	// Keep the literal text the user's layout produced, when the key really
	// produced text. Chord normalisation folds shift into the letter and
	// lower-cases ctrl'd letters, which is right for keymap lookup and wrong for
	// what the agent should receive.
	if t := k.Key().Text; t != "" && ev.Mods&(pane.ModCtrl|pane.ModAlt|pane.ModSuper) == 0 {
		ev.Text, ev.Code = t, ""
	}
	return ev
}

// paneMouseEvent converts a bubbletea mouse message into a [pane.MouseEvent] in
// SCREEN coordinates. Translating to pane-local happens after hit-testing.
func paneMouseEvent(msg tea.MouseMsg) (pane.MouseEvent, bool) {
	m := msg.Mouse()
	ev := pane.MouseEvent{X: m.X, Y: m.Y}
	switch msg.(type) {
	case tea.MouseClickMsg:
		ev.Action = pane.MousePress
	case tea.MouseReleaseMsg:
		ev.Action = pane.MouseRelease
	case tea.MouseMotionMsg:
		ev.Action = pane.MouseMotion
	case tea.MouseWheelMsg:
		ev.Action = pane.MousePress
	default:
		return pane.MouseEvent{}, false
	}
	switch m.Button {
	case tea.MouseLeft:
		ev.Button = pane.MouseLeft
	case tea.MouseMiddle:
		ev.Button = pane.MouseMiddle
	case tea.MouseRight:
		ev.Button = pane.MouseRight
	case tea.MouseWheelUp:
		ev.Button = pane.MouseWheelUp
	case tea.MouseWheelDown:
		ev.Button = pane.MouseWheelDown
	case tea.MouseWheelLeft:
		ev.Button = pane.MouseWheelLeft
	case tea.MouseWheelRight:
		ev.Button = pane.MouseWheelRight
	default:
		ev.Button = pane.MouseNone
	}
	if m.Mod&tea.ModShift != 0 {
		ev.Mods |= pane.ModShift
	}
	if m.Mod&tea.ModAlt != 0 {
		ev.Mods |= pane.ModAlt
	}
	if m.Mod&tea.ModCtrl != 0 {
		ev.Mods |= pane.ModCtrl
	}
	return ev, true
}

// bindTarget points the dispatcher at the focused pane's backend, so a key
// cannot land in the pane that used to have focus.
func (pv *paneView) bindTarget() {
	if len(pv.slots) == 0 && pv.primed {
		// Input can arrive before the first frame — a key pressed in the same
		// tick the view opened. Build the slot table rather than drop the key
		// on the floor; the paint pass rebuilds it idempotently.
		pv.buildSlots()
	}
	if pv.dispFor == pv.focused() && pv.dispFor != "" {
		return
	}
	pv.dispFor = pv.focused()
	be := pv.backend()
	mode := pv.disp.Mode()
	if be == nil {
		pv.disp = input.NewDispatcher(pv.keymap, nil)
	} else {
		pv.disp = input.NewDispatcher(pv.keymap, be)
	}
	// Focus moving drops the pane back to passthrough, which is what
	// Dispatcher.SetMode exists for: command mode is about one pane's keyboard.
	if mode == input.ModeCopy {
		mode = input.ModePassthrough
	}
	pv.disp.SetMode(mode)
}

// paneAction is what a resolved hv action wants the Console to do that the pane
// view cannot do itself.
type paneAction uint8

// Pane-view outcomes.
const (
	paneStay     paneAction = iota // nothing further
	paneConsole                    // leave the pane view for the Inbox
	paneProjects                   // leave it for the project picker
	paneGrid                       // turn the grid on or off
)

// key routes one key press. It returns the outcome and a tea.Cmd for whatever
// has to touch the Manager off the render path.
func (pv *paneView) key(k tea.KeyPressMsg) (paneAction, tea.Cmd) {
	if pv.help {
		// The help overlay swallows one key and goes away, including the keys
		// that would otherwise act. A `?` screen you can act from behind is how
		// a stray x closes a pane you cannot see.
		pv.help = false
		pv.scr.dirty = true
		return paneStay, nil
	}
	if pv.ws != nil {
		return pv.wsKey(k)
	}
	if pv.copy.findOpen() {
		// The scrollback search prompt takes every key until enter or esc.
		return pv.findKey(k)
	}
	pv.bindTarget()
	// A key the user sends to the agent means they have moved on from whatever
	// the last action said. Nothing else on this path ever cleared pv.status,
	// so a "close failed: pane is busy" stayed in the status bar for the rest
	// of the session — and that one line is the only thing telling the user
	// where their keystrokes are going, so a stale failure sitting in it is
	// worse than a blank one.
	//
	// Cleared BEFORE the dispatcher runs, so a message this keystroke itself
	// produces survives. Only an actual change dirties the buffer: clearing
	// unconditionally would mark the screen dirty on every keystroke and undo
	// the frame caching screen.go exists for.
	if pv.status != "" {
		pv.status = ""
		pv.scr.dirty = true
	}
	if pv.disp.Mode() == input.ModePassthrough && pv.focusedExited() && !pv.isPrefix(k) {
		// The agent is gone, so there is nothing for this key to reach. Sending
		// it anyway failed in the backend for every keystroke and logged a
		// warning per key. The status row already says what to do (exitBit),
		// and the one thing worth doing here is the restart it names.
		if isRestartKey(k.String()) {
			return paneStay, pv.restartFocused(pv.drawSize(pv.w, pv.h))
		}
		return paneStay, nil
	}
	ev := paneKeyEvent(k)
	res, err := pv.disp.Key(ev)
	if err != nil {
		pv.status = err.Error()
	}
	if res.Action == input.ActNone {
		// Passed to the pane (or swallowed in command mode). Either way hv has
		// nothing to do and must not repaint from here: the backend's own
		// Damage will carry the echo on the next frame.
		return paneStay, nil
	}
	return pv.act(res)
}

// act performs one resolved hv action.
func (pv *paneView) act(res input.Resolution) (paneAction, tea.Cmd) {
	if pv.float {
		switch res.Action {
		case input.ActSplitRight, input.ActSplitDown, input.ActGrid,
			input.ActNextSession, input.ActPrevSession, input.ActWorkspaces:
			// The panel is for talking to the overseer. A split would start a
			// second agent inside the overseer's own session, and the grid or
			// another agent would swap the panel's content under the user; all
			// of those belong to the full pane view, one enter away.
			pv.status = "not in the overseer panel: open the overseer full screen (enter on its row) for that"
			pv.scr.dirty = true
			return paneStay, nil
		}
	}
	switch res.Action {
	case input.ActEnterCopy:
		return paneStay, pv.enterScroll()

	case input.ActEnterCommand, input.ActCancel, input.ActSendPrefix:
		// Mode changes only. The dispatcher already applied them; the status
		// bar reads Mode() so the user can see where their keys are going.
		pv.status = ""
		if pv.copy != nil {
			pv.copy = nil
			pv.full = true
		}
		pv.scr.dirty = true
		return paneStay, nil

	case input.ActHelp:
		pv.help = true
		return paneStay, nil

	case input.ActConsole, input.ActDetach:
		// Detaching never kills anything: session's package doc makes that the
		// whole reason a multiplexer exists rather than a terminal.
		pv.status = ""
		return paneConsole, nil

	case input.ActGrid:
		pv.status = ""
		return paneGrid, nil

	case input.ActWorkspaces:
		return pv.openWorkspacePicker()

	case input.ActSplitRight, input.ActSplitDown:
		if pv.grid {
			pv.status = "open this agent first (" + pv.prefixHint("z") + "), then split it"
			pv.scr.dirty = true
			return paneStay, nil
		}
		return pv.split(res.Action)
	}
	return pv.act2(res)
}

// split adds a pane beside or below the focused one, running a new agent in the
// focused pane's folder.
//
// The spec has to carry the command. It used to carry only the split, and the
// daemon refuses a pane with nothing to run, so every split on a real session
// failed with "new pane: no command".
func (pv *paneView) split(a input.Action) (paneAction, tea.Cmd) {
	spec := session.PaneSpec{
		Target:  pv.focused(),
		Command: append([]string(nil), defaultPaneCommand...),
	}
	if s, ok := pv.slot(pv.focused()); ok {
		spec.Dir = s.info.Dir
	}
	switch a {
	case input.ActSplitRight:
		spec.Split = layout.Columns
	case input.ActSplitDown:
		spec.Split = layout.Rows
	default:
		return paneStay, nil
	}
	return paneStay, pv.mgrCmd("split", func(ctx context.Context) error {
		_, err := pv.mgr.NewPane(ctx, pv.sid, spec)
		return err
	})
}

// exitBit is the status row's line about a focused pane that has exited: what
// happened, and the key that clears it away. Without the key it was a fact with
// no way forward, and typing into the dead pane did nothing visible.
func (pv *paneView) exitBit(pi session.PaneInfo, room int) string {
	closeKey := pv.prefixHint("x")
	// A background job may have started after restore checked the listing.
	// Recognise the refusal, but never copy arbitrary terminal text into the status bar.
	if pi.ExitCode == 1 {
		if a, ok := agents.ForCommand(pi.Command); ok && a.Name == "claude" {
			if s, ok := pv.slot(pi.ID); ok && s.be != nil && backgroundRefusal(s.be) {
				hint := "running in background · claude agents · " + closeKey + " closes it"
				if displayWidth(hint) > room {
					return "background: claude agents · " + closeKey + " close"
				}
				return hint
			}
		}
	}
	return exitSummary(pi) + " · r restarts it · " + closeKey + " closes it"
}

func backgroundRefusal(be pane.PaneBackend) bool {
	snap, err := be.Snapshot()
	if err != nil {
		return false
	}
	// Wrapping can break a word or drop the space at the end of a row.
	const refusal = "Your most recent conversation is running in the background"
	text := strings.Join(pane.SnapshotText(snap), "")
	return strings.Contains(strings.ReplaceAll(text, " ", ""), strings.ReplaceAll(refusal, " ", ""))
}

// focusedExited reports whether the pane the keyboard points at has exited.
func (pv *paneView) focusedExited() bool {
	s, ok := pv.slot(pv.focused())
	return ok && s.info.Exited
}

// isPrefix reports whether a key press is hv's prefix chord.
func (pv *paneView) isPrefix(k tea.KeyPressMsg) bool {
	c, err := input.ParseChord(k.Keystroke())
	return err == nil && c == pv.keymap.Prefix
}

// closeCmd closes one pane, and the agent's session with it when that was its
// last pane: a session with no panes left is a husk that showed "has no panes",
// answered a second close with a protocol error, and stayed in `hv ls` forever.
func (pv *paneView) closeCmd(sid session.ID, id session.PaneID) tea.Cmd {
	if id == "" {
		pv.status = "nothing to close here"
		pv.scr.dirty = true
		return nil
	}
	if pv.mgr == nil {
		pv.status = "this view is read-only: hv is not connected to the agents"
		return nil
	}
	name := string(sid)
	if pv.grid {
		for _, in := range pv.gridList {
			if in.ID == sid && in.Name != "" {
				name = in.Name
			}
		}
	} else if pv.info.Name != "" {
		name = pv.info.Name
	}
	mgr := pv.mgr
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = paneMsg{Verb: "close", Err: fmt.Errorf("close unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mgr.ClosePane(ctx, sid, id); err != nil {
			return paneMsg{Verb: "close", Err: err}
		}
		// Another client can add or close panes in a hidden workspace
		// between the last frame and this command. Never decide to end
		// the whole session from that frame's pane count.
		info, err := mgr.Get(ctx, sid)
		if err != nil {
			return paneMsg{Verb: "close", Err: err}
		}
		if totalPanes(info) != 0 {
			return paneMsg{Verb: "close"}
		}
		if err := mgr.Kill(ctx, sid); err != nil {
			return paneMsg{Verb: "close", Err: err}
		}
		return paneMsg{Verb: "close", Ended: sid, Name: name}
	}
}

// act2 is the rest of act: the actions that mean the same thing in the grid.
func (pv *paneView) act2(res input.Resolution) (paneAction, tea.Cmd) {
	switch res.Action {
	case input.ActClosePane:
		sid, id := pv.target()
		return paneStay, pv.closeCmd(sid, id)

	case input.ActRestart:
		return paneStay, pv.restartFocused(pv.drawSize(pv.w, pv.h))

	case input.ActResizeLeft:
		return paneStay, pv.resizeKey(layout.Left)
	case input.ActResizeDown:
		return paneStay, pv.resizeKey(layout.Down)
	case input.ActResizeUp:
		return paneStay, pv.resizeKey(layout.Up)
	case input.ActResizeRight:
		return paneStay, pv.resizeKey(layout.Right)

	case input.ActZoom:
		if pv.grid {
			// In the grid, zoom means "this agent, full screen".
			sid := pv.sid
			return paneStay, func() tea.Msg { return paneSessionMsg{ID: sid} }
		}
		id := pv.focused()
		want := pv.info.Zoomed == ""
		return paneStay, pv.mgrCmd("zoom", func(ctx context.Context) error {
			return pv.mgr.Zoom(ctx, pv.sid, id, want)
		})

	case input.ActFocusLeft:
		return pv.focusDir(layout.Left)
	case input.ActFocusRight:
		return pv.focusDir(layout.Right)
	case input.ActFocusUp:
		return pv.focusDir(layout.Up)
	case input.ActFocusDown:
		return pv.focusDir(layout.Down)

	case input.ActFocusNext:
		return pv.focusIndex(pv.indexOfFocus() + 1)
	case input.ActFocusPane:
		return pv.focusIndex(res.Arg - 1)

	case input.ActNextSession:
		if pv.grid {
			pv.gridStep(1)
			return paneStay, nil
		}
		return paneStay, pv.sessionStepCmd(1)
	case input.ActPrevSession:
		if pv.grid {
			pv.gridStep(-1)
			return paneStay, nil
		}
		return paneStay, pv.sessionStepCmd(-1)

	case input.ActPasteClipboard:
		// hv does not read the system clipboard itself. The terminal's own
		// paste already arrives as one bracketed paste and goes through the
		// same gate, so that is the path to point at.
		pv.status = "paste with your terminal's paste key (ctrl+v or right-click): it arrives as one safe paste"
		pv.scr.dirty = true
		return paneStay, nil

	case input.ActScrollUp, input.ActScrollDown, input.ActScrollPageUp,
		input.ActScrollPageDown, input.ActScrollTop, input.ActScrollBottom,
		input.ActSelectStart, input.ActCopySelection,
		input.ActSearchForward, input.ActSearchBackward, input.ActSearchNext, input.ActSearchPrev:
		return pv.scrollAct(res.Action)
	}
	return paneStay, nil
}

func (pv *paneView) indexOfFocus() int {
	for i, s := range pv.slots {
		if s.id == pv.focused() {
			return i
		}
	}
	return 0
}

// focusIndex focuses the nth visible pane in reading order, wrapping. Wrapping
// is right here and wrong in the Inbox: the panes are a ring on one screen, not
// a list whose top section means "urgent".
func (pv *paneView) focusIndex(i int) (paneAction, tea.Cmd) {
	if len(pv.slots) == 0 {
		return paneStay, nil
	}
	i = ((i % len(pv.slots)) + len(pv.slots)) % len(pv.slots)
	return paneStay, pv.focusCmd(pv.slots[i].id)
}

// focusDir moves focus geometrically. It hit-tests the rectangles layout
// produced; it does not recompute them.
func (pv *paneView) focusDir(d layout.Dir) (paneAction, tea.Cmd) {
	from, ok := pv.slot(pv.focused())
	if !ok {
		return paneStay, nil
	}
	if id, ok := nearestInDir(pv.slots, from, d); ok {
		return paneStay, pv.focusCmd(id)
	}
	return paneStay, nil
}

// nearestInDir picks the pane adjacent to `from` in direction d: of the panes
// whose rectangle lies that way AND overlaps on the perpendicular axis, the
// nearest edge wins; ties break towards the one nearer the origin, so the choice
// is deterministic.
func nearestInDir(slots []paneSlot, from paneSlot, d layout.Dir) (session.PaneID, bool) {
	best := session.PaneID("")
	bestDist, bestTie := 0, 0
	for _, s := range slots {
		if s.id == from.id {
			continue
		}
		var dist int
		switch d {
		case layout.Left:
			if s.outer.X+s.outer.Width > from.outer.X || !spansOverlap(s.outer.Y, s.outer.Height, from.outer.Y, from.outer.Height) {
				continue
			}
			dist = from.outer.X - (s.outer.X + s.outer.Width)
		case layout.Right:
			if s.outer.X < from.outer.X+from.outer.Width || !spansOverlap(s.outer.Y, s.outer.Height, from.outer.Y, from.outer.Height) {
				continue
			}
			dist = s.outer.X - (from.outer.X + from.outer.Width)
		case layout.Up:
			if s.outer.Y+s.outer.Height > from.outer.Y || !spansOverlap(s.outer.X, s.outer.Width, from.outer.X, from.outer.Width) {
				continue
			}
			dist = from.outer.Y - (s.outer.Y + s.outer.Height)
		case layout.Down:
			if s.outer.Y < from.outer.Y+from.outer.Height || !spansOverlap(s.outer.X, s.outer.Width, from.outer.X, from.outer.Width) {
				continue
			}
			dist = s.outer.Y - (from.outer.Y + from.outer.Height)
		default:
			continue
		}
		tie := s.outer.Y*4096 + s.outer.X
		if best == "" || dist < bestDist || (dist == bestDist && tie < bestTie) {
			best, bestDist, bestTie = s.id, dist, tie
		}
	}
	return best, best != ""
}

// spansOverlap reports whether two 1-D spans share at least one cell.
func spansOverlap(a, aLen, b, bLen int) bool { return a < b+bLen && b < a+aLen }

// mouse routes a mouse event to the pane under the pointer.
//
// A click on an unfocused pane focuses it AND is delivered, because that is what
// a terminal user expects of a click in a text area: the caret lands where they
// clicked. Wheel events are delivered without moving focus — scrolling a pane
// you are reading must not steal the keyboard from the pane you are typing in.
func (pv *paneView) mouse(msg tea.MouseMsg) (paneAction, tea.Cmd) {
	ev, ok := paneMouseEvent(msg)
	if !ok {
		return paneStay, nil
	}
	if pv.drag != nil {
		// The drag owns the mouse until the button comes up. Anything else
		// arriving first means the release was lost (it happened outside the
		// window), so the drag ends where it is.
		if ev.Action == pane.MouseMotion {
			pv.dragTo(ev.X, ev.Y)
			return paneStay, nil
		}
		return paneStay, pv.dropDivider()
	}
	if pv.ws != nil {
		return paneStay, nil
	}
	if ev.Action == pane.MousePress && ev.Button == pane.MouseLeft && pv.startDrag(ev.X, ev.Y) {
		return paneStay, nil
	}
	if pv.isTabRow(ev) {
		return pv.tabClick(ev.X)
	}
	// The wheel belongs to scrollback whenever the program in the pane has not
	// asked for the mouse itself — which an agent TUI has not. Otherwise the
	// wheel would be a dead control in the one place people reach for it.
	if input.IsWheel(ev.Button) && (ev.Button == pane.MouseWheelUp || ev.Button == pane.MouseWheelDown) {
		up := ev.Button == pane.MouseWheelUp
		if pv.copy != nil {
			pv.scrollWheel(up)
			return paneStay, nil
		}
		if up && !pv.programWantsMouse() {
			pv.bindTarget()
			pv.disp.SetMode(input.ModeCopy)
			return paneStay, pv.enterScroll()
		}
	}
	if pv.copy != nil {
		return paneStay, nil
	}
	s, ok := paneAt(pv.slots, ev.X, ev.Y)
	if !ok {
		return paneStay, nil
	}
	var cmd tea.Cmd
	if s.id != pv.focused() && ev.Action == pane.MousePress && !input.IsWheel(ev.Button) {
		cmd = pv.focusCmd(s.id)
	}
	// Pane-local coordinates. A click on the border is not inside the content,
	// so it focuses and nothing more.
	local := ev
	local.X, local.Y = ev.X-s.content.X, ev.Y-s.content.Y
	if local.X < 0 || local.Y < 0 || local.X >= s.content.Width || local.Y >= s.content.Height {
		return paneStay, cmd
	}
	if s.be != nil {
		// Straight to the backend: SendMouse is a silent no-op when the program
		// never enabled reporting, which is the backend's job to know.
		if err := s.be.SendMouse(local); err != nil {
			pv.status = err.Error()
		}
	}
	return paneStay, cmd
}

// paneAt hit-tests the pane rectangles. The outer rectangle is used, so a click
// on a border still names its pane.
func paneAt(slots []paneSlot, x, y int) (paneSlot, bool) {
	for _, s := range slots {
		if x >= s.outer.X && y >= s.outer.Y &&
			x < s.outer.X+s.outer.Width && y < s.outer.Y+s.outer.Height {
			return s, true
		}
	}
	return paneSlot{}, false
}

// paste delivers pasted text to the focused pane through the dispatcher, which
// is the one path that keeps the ADR-001 gate intact. See the file comment.
func (pv *paneView) paste(text string) (paneAction, tea.Cmd) {
	if pv.ws != nil {
		if pv.ws.isEditing() {
			pv.ws.input = append(pv.ws.input, []rune(flattenPaste(text))...)
			pv.ws.note = ""
			pv.lastFrame = ""
			pv.scr.dirty = true
		}
		return paneStay, nil
	}
	pv.bindTarget()
	rep, err := pv.disp.PasteText([]byte(text))
	switch {
	case err != nil:
		pv.status = err.Error()
	case rep.Truncated:
		pv.status = fmt.Sprintf("pasted %d bytes (truncated)", rep.Bytes)
	case rep.Markers > 0:
		pv.status = fmt.Sprintf("pasted %d bytes (%d embedded paste marker(s) stripped)", rep.Bytes, rep.Markers)
	}
	pv.scr.dirty = true
	return paneStay, nil
}

// ---------------------------------------------------------------- commands

// paneMsg reports a completed Manager call from the pane view.
type paneMsg struct {
	Verb string
	Err  error
	// Ended is set when the call ended a whole session (its last pane was
	// closed), and Name is that session's name for the status line.
	Ended    session.ID
	Name     string
	reported [2]int // viewport sent by a non-grid resize
}

// paneSessionMsg switches the pane view to another session.
type paneSessionMsg struct {
	ID  session.ID
	Err error
}

// mgrCmd wraps a Manager mutation: context-bounded, panic-proof (a panic in a
// tea.Cmd goroutine costs the user their shell, not just a frame), and it always
// reports back so the status bar can say what happened.
func (pv *paneView) mgrCmd(verb string, fn func(context.Context) error) tea.Cmd {
	if pv.mgr == nil {
		pv.status = "this view is read-only: hv is not connected to the agents"
		return nil
	}
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = paneMsg{Verb: verb, Err: fmt.Errorf("%s unavailable: %v", verb, r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return paneMsg{Verb: verb, Err: fn(ctx)}
	}
}

func (pv *paneView) focusCmd(id session.PaneID) tea.Cmd {
	if pv.grid {
		// Focus in the grid is this view's own: which tile has the keyboard.
		if s, ok := pv.slot(id); ok {
			pv.gridFocus(s.sid)
		}
		return nil
	}
	return pv.mgrCmd("focus", func(ctx context.Context) error {
		return pv.mgr.Focus(ctx, pv.sid, id)
	})
}

// sessionStepCmd moves to the next or previous session the Manager owns.
func (pv *paneView) sessionStepCmd(delta int) tea.Cmd {
	if pv.mgr == nil {
		return nil
	}
	cur := pv.sid
	mgr := pv.mgr
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = paneSessionMsg{Err: fmt.Errorf("session list unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		list, err := mgr.List(ctx)
		if err != nil {
			return paneSessionMsg{Err: err}
		}
		if len(list) == 0 {
			return paneSessionMsg{Err: fmt.Errorf("no sessions")}
		}
		at := 0
		for i, s := range list {
			if s.ID == cur {
				at = i
			}
		}
		next := ((at+delta)%len(list) + len(list)) % len(list)
		return paneSessionMsg{ID: list[next].ID}
	}
}

// programWantsMouse reports whether the focused pane's program enabled mouse
// reporting. Unknown counts as no: the common case is an agent that never did.
func (pv *paneView) programWantsMouse() bool {
	be := pv.backend()
	if be == nil {
		return false
	}
	m, ok := be.(interface{ Modes() pane.Modes })
	return ok && m.Modes().MouseReporting
}
