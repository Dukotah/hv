package pane

import (
	"bytes"
	"errors"
	"fmt"
	"image/color"
	"io"
	"strings"
	"sync"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// DefaultSnapshotScrollback is how many trailing scrollback lines [VT.Snapshot]
// carries by default.
//
// roadmap.go item 3 left this number to 2b, so here it is, with the reasoning:
// a snapshot exists to repaint a reattaching client, and the only scrollback it
// has to carry is "enough that the user can scroll up a screen or two before the
// live ring takes over". 1000 lines is five to twenty screens — more than anyone
// scrolls by hand before giving up and searching — while a 1000x200 window of
// run-length-encoded JSON compresses to the low hundreds of kilobytes, which is
// a sane thing to put on a control socket. The live ring stays at
// cvt.DefaultScrollbackSize (10k lines); this only bounds what travels.
//
// [VT.SnapshotWindow] overrides it for one snapshot, which is what the daemon's
// SnapshotFetchRequest.ScrollbackLines plumbs through;
// [VT.SetSnapshotScrollbackLines] changes this pane's default.
const DefaultSnapshotScrollback = 1000

// VT is the real [PaneBackend]: hv's types over charm.land/cvt.
//
// cvt is charmbracelet/x/vt under its released name: v1.0.0 is x/vt v0.1.1's
// code with the same exported API, plus three fixes (SGR 21 as a double
// underline, ED 2 filling with the current background, and a wide character
// that does not fit at the end of a line wrapping to the next one).
// The comments below say x/vt where they describe behaviour that predates the
// rename; all of it still holds.
//
// It is the ADR-001 adapter and nothing else. Exactly as [PaneBackend] requires,
// it owns no PTY, no process and no goroutine — [Pane] owns those — so a VT is
// safe to construct in a test, and the emulator is the only thing behind it.
//
// # Locking
//
// cvt.SafeEmulator already serialises one writer against many readers, so VT adds
// a lock for one reason: damage.
//
// x/vt exposes damage as the emulator's Touched() slice, and exposes no way to
// clear it (vt.Screen.ClearTouched exists, but the active Screen is unreachable
// from the Emulator). [PaneBackend.Damage] is specified as a *drain*, so VT
// clears the slice's entries itself — a nil entry is exactly what x/vt's own
// ClearTouched produces, and x/vt regrows the slice on the next touch. That write
// happens outside SafeEmulator's lock, so VT.mu serialises every call that
// mutates or drains the grid (Write, Resize, Damage, Snapshot, Restore) against
// each other. Pure readers (Cell, Cursor, Size, AltScreen) do not take it: they
// go through SafeEmulator's own read lock and never look at Touched, so paint
// code is never blocked by a write.
//
// mu is therefore the "one writer" of the [PaneBackend] contract, not an extra
// layer of safety on top of it.
type VT struct {
	// osc guards the parser against 0x9C inside OSC strings; guarded by mu.
	osc oscGuard

	// mu guards grid mutation and the damage drain. See the type comment.
	mu sync.Mutex
	em *cvt.SafeEmulator

	// pending is damage VT knows about that the emulator's Touched() does not
	// report: a resize blanks x/vt's Touched slice, and Restore repaints
	// everything, so both record a full-screen region here instead of letting a
	// renderer believe nothing changed.
	pending []Region

	// meta guards the state VT learns from emulator callbacks rather than by
	// asking. Callbacks fire from inside Write (so under mu and under the
	// emulator's own lock), which is why they get their own lock: nothing that
	// holds meta ever takes mu or touches the emulator.
	meta  sync.RWMutex
	title string
	modes Modes
	// The three mouse tracking modes, tracked separately but reported as the
	// single [Modes].MouseReporting flag: hv only ever asks "does the program
	// want the mouse", and x/vt's mode map is unexported, so turning one of the
	// three off has to be answered from hv's own record of the other two.
	mouseNormal, mouseButton, mouseAny bool

	// snapshotScrollbackLines overrides [DefaultSnapshotScrollback] for this
	// pane. Zero means the default; negative means carry no scrollback.
	//
	// It is guarded by mu and reached through
	// [VT.SetSnapshotScrollbackLines] / [VT.SnapshotWindow], not as an exported
	// field: the daemon serves snapshot.fetch from the connection's goroutine
	// while the pump is writing, so a plain field would be written with no lock
	// at all — a data race on every fetch, and, with two clients attached, one
	// client's window silently applied to the other's snapshot.
	snapshotScrollbackLines int

	closed bool
}

var _ PaneBackend = (*VT)(nil)

// NewVT returns a backend sized cols x rows.
//
// scrollbackLines bounds the live scrollback ring; <= 0 uses
// cvt.DefaultScrollbackSize. This is the "ring buffer, bounded by config" the
// roadmap asks 2b for — the bound lives here because x/vt owns the ring, and hv
// only gets to choose its size.
func NewVT(cols, rows, scrollbackLines int) *VT {
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	v := &VT{em: cvt.NewSafeEmulator(cols, rows)}
	// x/vt's recognised-mode defaults, mirrored so that a snapshot taken before
	// the program sets anything is still truthful. Callbacks keep them current.
	v.modes = Modes{CursorVisible: true, AutoWrap: true}
	// Callbacks are installed before the emulator can be written to, so this
	// reaches past SafeEmulator's lock safely: nothing else holds it yet.
	v.em.Emulator.SetCallbacks(cvt.Callbacks{
		Title:            v.onTitle,
		CursorVisibility: v.onCursorVisibility,
		EnableMode:       func(m ansi.Mode) { v.onMode(m, true) },
		DisableMode:      func(m ansi.Mode) { v.onMode(m, false) },
	})
	if scrollbackLines > 0 {
		v.em.SetScrollbackSize(scrollbackLines)
	}
	return v
}

// Name implements [PaneBackend]. It is the string a snapshot carries in its
// Backend field, for diagnosis only (no reader refuses another backend's
// snapshot). ADR-001 calls this backend x/vt, cvt's earlier name.
func (v *VT) Name() string { return "cvt" }

func (v *VT) onTitle(t string) {
	v.meta.Lock()
	v.title = t
	v.meta.Unlock()
}

func (v *VT) onCursorVisibility(visible bool) {
	v.meta.Lock()
	v.modes.CursorVisible = visible
	v.meta.Unlock()
}

// onMode records the modes a snapshot has to carry. Only the modes [Modes] names
// are tracked; everything else the program set stays the emulator's business,
// because hv could only replay it wrongly.
//
// The switch is on the concrete mode type, not on Mode()'s integer: ANSI mode 4
// and DEC mode 4 are different modes with the same number, and ansi.Mode is an
// interface precisely so they stay apart.
func (v *VT) onMode(m ansi.Mode, on bool) {
	dec, ok := m.(ansi.DECMode)
	if !ok {
		return
	}
	v.meta.Lock()
	defer v.meta.Unlock()
	switch dec {
	case ansi.ModeBracketedPaste:
		v.modes.BracketedPaste = on
	case ansi.ModeFocusEvent:
		v.modes.FocusEvents = on
	case ansi.ModeCursorKeys:
		v.modes.ApplicationCursorKeys = on
	case ansi.ModeNumericKeypad:
		v.modes.ApplicationKeypad = on
	case ansi.ModeAutoWrap:
		v.modes.AutoWrap = on
	case ansi.ModeOrigin:
		v.modes.OriginMode = on
	case ansi.ModeTextCursorEnable:
		v.modes.CursorVisible = on
	case ansi.ModeMouseNormal, ansi.ModeMouseButtonEvent, ansi.ModeMouseAnyEvent:
		// Any of the three tracking modes means "the program wants the mouse".
		// They collapse into one flag because that is the only question hv asks;
		// the encoding modes (1006/1015/1016) stay the backend's business.
		switch dec {
		case ansi.ModeMouseNormal:
			v.mouseNormal = on
		case ansi.ModeMouseButtonEvent:
			v.mouseButton = on
		case ansi.ModeMouseAnyEvent:
			v.mouseAny = on
		}
		v.modes.MouseReporting = v.mouseNormal || v.mouseButton || v.mouseAny
	case decModeReverseVideo:
		v.modes.ReverseVideo = on
	}
}

// decModeReverseVideo is DECSCNM. x/ansi v0.12.0 has no constant for it and
// x/vt does not list it among its recognised modes, so hv names it here: a
// program that sets it still gets it recorded in a snapshot, even though x/vt
// will not act on it.
const decModeReverseVideo ansi.DECMode = 5

// Write implements [PaneBackend]. It consumes all of p and blocks only on the
// emulator's own lock.
//
// A sequence split across Writes is the normal case and x/vt's parser buffers
// it, which is the whole reason this adapter does no parsing of its own.
func (v *VT) Write(p []byte) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return 0, ErrClosed
	}
	// See oscGuard: a title containing byte 0x9C must not reach the parser raw.
	// The caller is told len(p) either way — every byte it gave was consumed,
	// whether or not the emulator was handed the same number.
	if _, err := v.em.Write(v.osc.filter(p, v.onTitle)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Resize implements [PaneBackend].
//
// Reflow policy, which roadmap.go item 2 leaves to this lane: hv does NOT
// reflow. x/vt's buffer resize truncates or pads each row and keeps the cursor
// in bounds; wrapped lines are not rejoined and re-split. That is the right
// trade for hv's first-class citizen, because an agent TUI repaints its whole
// frame on SIGWINCH, so a reflowed row would be overwritten microseconds later
// anyway. What matters is not dropping the resize, and not letting the PTY and
// the grid disagree about the size — see [Pane.Resize] for the ordering.
//
// Resize is reported as full damage, via pending: x/vt blanks its Touched slice
// on resize, so without this a renderer would be told nothing changed after the
// grid changed shape.
func (v *VT) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 {
		return fmt.Errorf("pane: resize to %dx%d: size must be positive", cols, rows)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return ErrClosed
	}
	v.keepRowsOnShrink(rows)
	v.em.Resize(cols, rows)
	v.pending = append(v.pending[:0], Region{Width: cols, Height: rows})
	return nil
}

// keepRowsOnShrink scrolls the rows a shrink is about to cut off into the
// scrollback, instead of letting them be thrown away.
//
// x/vt's resize truncates the grid, and it truncates from the BOTTOM — but a
// terminal's content is anchored at the bottom: the prompt, the cursor and the
// newest output are there. A real terminal made shorter keeps those rows and
// pushes the oldest ones up into history. Without this, attaching from a
// smaller window (which shrinks the pane) silently deleted a screenful of
// output from the middle of the scrollback: the rows above were already in
// history, the rows below survived, and the ones in between were gone.
//
// It is done with the emulator's own scrolling — move to the last row, feed
// line feeds — because that is the one path that files rows into x/vt's
// scrollback ring; then the cursor is put back where the same text now is. On
// the alternate screen there is no history to keep and nothing is done.
func (v *VT) keepRowsOnShrink(rows int) {
	old := v.em.Height()
	if rows >= old || v.em.IsAltScreen() {
		return
	}
	cur := v.em.CursorPosition()
	k := cur.Y + 1 - rows // rows above the new top, counted from the cursor
	if k <= 0 {
		return
	}
	seq := fmt.Sprintf("\x1b7\x1b[%d;1H%s\x1b8\x1b[%dA", old, strings.Repeat("\n", k), k)
	_, _ = v.em.Write([]byte(seq))
}

// Size implements [PaneBackend].
func (v *VT) Size() (int, int) { return v.em.Width(), v.em.Height() }

// Cell implements [PaneBackend]. The returned Cell is a value and shares no
// storage with the emulator: SafeEmulator clones the cell, and the conversion
// copies again into hv's own type.
func (v *VT) Cell(col, row int) (Cell, bool) {
	cols, rows := v.Size()
	if col < 0 || row < 0 || col >= cols || row >= rows {
		return Cell{}, false
	}
	c := v.em.CellAt(col, row)
	if c == nil {
		return Cell{}, false
	}
	return fromUVCell(c), true
}

// Cursor implements [PaneBackend].
//
// Pen is left zero: x/vt keeps the cursor's pen on its unexported Screen and
// offers no accessor, and [PaneBackend] does not let hv reach past the seam to
// get it. Nothing in hv paints with Pen today; see the lane notes in gaps.
func (v *VT) Cursor() Cursor {
	pos := v.em.CursorPosition()
	style, blink := v.em.CursorStyle()
	return Cursor{
		X:        pos.X,
		Y:        pos.Y,
		Style:    CursorStyle(style),
		Hidden:   v.em.CursorHidden(),
		Blinking: blink,
		// x/vt has no viewport scrollback offset for the cursor, so the cursor
		// is always on screen. [Cursor].OffScreen is libghostty's; adapters for
		// x/vt set it false, as the contract says.
	}
}

// Damage implements [PaneBackend]: it returns and clears the regions changed
// since the last call.
//
// This is the method the renderer's cost depends on, so it returns per-line
// rectangles from x/vt's Touched() and nothing more. Returning the whole screen
// here would be a legal answer and a permanent O(screen) repaint, which is
// exactly what roadmap.go item 4 warns about.
//
// One column of deliberate over-report: x/vt's LineData.LastCell is exclusive
// when it comes from TouchLine(x, y, n) and inclusive when it comes from
// Touch(x, y) (n == 0). Over-reporting is legal and under-reporting is a
// correctness bug, so the width is (LastCell - FirstCell + 1), clamped.
func (v *VT) Damage() []Region {
	v.mu.Lock()
	defer v.mu.Unlock()

	out := v.pending
	v.pending = nil

	cols, rows := v.em.Width(), v.em.Height()
	touched := v.em.Touched()
	for y := 0; y < len(touched); y++ {
		ld := touched[y]
		if ld == nil {
			continue
		}
		// Drain, the way vt.Screen.ClearTouched does: a nil entry means
		// "unchanged", and x/vt regrows the slice on the next touch.
		touched[y] = nil
		if y >= rows {
			continue
		}
		x0 := max(ld.FirstCell, 0)
		if x0 >= cols {
			continue
		}
		w := ld.LastCell - x0 + 1
		if w <= 0 {
			w = 1
		}
		if x0+w > cols {
			w = cols - x0
		}
		out = append(out, Region{X: x0, Y: y, Width: w, Height: 1})
	}
	return out
}

// AltScreen implements [PaneBackend].
//
// It is asked of the emulator rather than tracked from a mode flag because 1047,
// 1049 and a full reset all move the active screen, and because a pane must
// never file alt-screen frames into scrollback — x/vt already keeps the alt
// screen's scrollback separate, and this is how hv knows which it is looking at.
func (v *VT) AltScreen() bool { return v.em.IsAltScreen() }

// Input implements [PaneBackend]. The caller MUST drain it for the pane's whole
// life: x/vt writes key, mouse, paste and device-report bytes into an unbuffered
// pipe, so a pane that stops draining deadlocks its own input — and, because
// x/vt answers in-band resize (DEC 2048) from inside Resize while holding its
// lock, a pane that stops draining can deadlock its own *output* too.
//
// [Pane] starts that drain in Start and keeps it until Close.
func (v *VT) Input() io.Reader { return v.em }

// SendKey implements [PaneBackend]. The encoding is x/vt's, which is the point:
// it knows whether the program asked for application cursor keys or an
// application keypad, and hv does not.
//
// An unrecognised Code is dropped silently rather than returned as an error,
// because the alternative is losing a keystroke loudly instead of quietly. 2d
// owns the name set; [keyCodes] is the stable lowercase-ASCII table this lane
// needs in the meantime, and 2d replacing it is a one-file change.
func (v *VT) SendKey(k KeyEvent) error {
	if v.isClosed() {
		return ErrClosed
	}
	if !k.Press && k.Code == "" && k.Text == "" {
		return nil
	}
	key, ok := toUVKey(k)
	if !ok {
		return nil
	}
	v.em.SendKey(key)
	return nil
}

// SendMouse implements [PaneBackend]. x/vt returns an empty sequence when the
// program has not enabled reporting, so an unwanted event is already the silent
// no-op the contract demands.
func (v *VT) SendMouse(m MouseEvent) error {
	if v.isClosed() {
		return ErrClosed
	}
	v.em.SendMouse(toUVMouse(m))
	return nil
}

// Paste implements [PaneBackend]. THIS IS THE ADR-001 GATE.
//
// The text is handed to x/vt whole, minus the one thing that must not survive:
// an embedded paste marker. x/vt wraps the text in ESC[200~ / ESC[201~ exactly
// when the program set DECSET 2004 and sends it as one write, so a three-line
// paste reaches the agent as one three-line prompt rather than three submitted
// lines (zellij#3865, the bug that made its Windows port useless for agent
// work). Nothing here splits on newlines, and nothing here adds or removes the
// outer brackets. See TestGateMultiLinePasteIntoRealClaudeCode.
//
// # Why the text is sanitised
//
// x/vt's pasteSequence is a bare concatenation: ESC[200~ + text + ESC[201~. So
// text that itself contains ESC[201~ ENDS the paste early, and every byte after
// it arrives as live keystrokes — including a newline, which SUBMITS. That is
// both the gate's own failure (one paste becoming several submissions) and a
// prompt injection: hv's whole purpose is pasting agent-bound material that came
// from somewhere else — a stack trace, a diff, a web page, a file from an
// untrusted repo — and that material would otherwise be able to type commands
// into the agent and press Enter.
//
// So the markers are removed from the payload before it is handed over, which is
// what every careful terminal does (and what the contract's "a backend that
// strips the brackets fails the gate" is NOT about: the outer pair is still
// added by x/vt exactly when DECSET 2004 is set). The start marker goes too: a
// stray ESC[200~ inside a paste is meaningless to the program and keeping it
// only confuses a receiver that counts markers. Both the 7-bit (ESC[) and 8-bit
// (0x9b) spellings are handled, because a program that received the 8-bit form
// would parse it identically.
//
// Removal, not escaping: there is no way to quote a marker inside a bracketed
// paste, and dropping six bytes of someone else's escape sequence is the only
// answer that cannot be turned into keystrokes. See
// TestVTPasteCannotBeUsedToInjectKeystrokes.
func (v *VT) Paste(text []byte) error {
	if v.isClosed() {
		return ErrClosed
	}
	v.em.Paste(string(sanitizePaste(text)))
	return nil
}

// pasteMarkers are the byte sequences that must not appear inside a paste
// payload: the 7-bit and 8-bit spellings of bracketed-paste start and end.
var pasteMarkers = [][]byte{
	[]byte("\x1b[200~"), []byte("\x1b[201~"),
	[]byte("\x9b200~"), []byte("\x9b201~"),
}

// sanitizePaste removes embedded bracketed-paste markers from a paste payload.
//
// It returns text unchanged (and without copying) when there is nothing to
// remove, which is every real paste; the scan is a plain byte search, so the
// cost on the common path is one pass over the payload and no allocation.
func sanitizePaste(text []byte) []byte {
	found := false
	for _, m := range pasteMarkers {
		if bytes.Contains(text, m) {
			found = true
			break
		}
	}
	if !found {
		return text
	}
	// To a fixpoint: removing one marker joins the bytes either side of it,
	// and they can spell another. "ESC[20" + 0x9b "201~" + "1~" loses its 8-bit
	// end marker and becomes a live 7-bit ESC[201~, which one pass over the
	// list handed to the program (found while writing FuzzSanitizePaste, whose
	// seeds keep it). Every pass that changes anything makes the payload
	// shorter, so this terminates.
	out := text
	for {
		n := len(out)
		for _, m := range pasteMarkers {
			out = bytes.ReplaceAll(out, m, nil)
		}
		if len(out) == n {
			return out
		}
	}
}

// Snapshot implements [PaneBackend].
//
// It holds mu for a grid copy and no longer, and it aliases nothing: every cell
// is converted into hv's own value type on the way out.
func (v *VT) Snapshot() (*Snapshot, error) { return v.snapshot(nil) }

// SetSnapshotScrollbackLines sets this pane's default snapshot window: zero
// restores [DefaultSnapshotScrollback], negative carries no scrollback.
func (v *VT) SetSnapshotScrollbackLines(n int) {
	v.mu.Lock()
	v.snapshotScrollbackLines = n
	v.mu.Unlock()
}

// SnapshotScrollbackLines returns the configured default snapshot window.
func (v *VT) SnapshotScrollbackLines() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.snapshotScrollbackLines
}

// SnapshotWindow is [VT.Snapshot] with the scrollback window given for this one
// call: zero means [DefaultSnapshotScrollback], negative means none.
//
// This, and not a field the caller sets first, is how the daemon serves
// snapshot.fetch. Two clients attached to one pane each ask for their own
// window, and a set-then-snapshot pair is both a data race and a way for one
// client's request to change the other's answer.
func (v *VT) SnapshotWindow(lines int) (*Snapshot, error) { return v.snapshot(&lines) }

func (v *VT) snapshot(window *int) (*Snapshot, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, ErrClosed
	}
	cols, rows := v.em.Width(), v.em.Height()
	alt := v.em.IsAltScreen()

	v.meta.RLock()
	s := &Snapshot{
		Backend:   v.Name(),
		Cols:      cols,
		Rows:      rows,
		AltScreen: alt,
		Title:     v.title,
		Modes:     v.modes.clone(),
	}
	v.meta.RUnlock()
	s.Cursor = v.cursorLocked()

	line := make([]Cell, cols)
	for y := 0; y < rows; y++ {
		for x := 0; x < cols; x++ {
			if c := v.em.CellAt(x, y); c != nil {
				line[x] = fromUVCell(c)
			} else {
				line[x] = Cell{}
			}
		}
		s.Grid = append(s.Grid, RowFromCells(line))
	}

	// Alt-screen frames never enter scrollback, so a snapshot taken on the alt
	// screen carries none — the main screen's ring is still there when the
	// program leaves the alt screen, and replaying it under an alt-screen grid
	// would be a lie.
	if !alt {
		want := v.snapshotScrollbackLines
		if window != nil {
			want = *window
		}
		if want == 0 {
			want = DefaultSnapshotScrollback
		}
		total := v.em.ScrollbackLen()
		s.Bounds = ScrollbackBounds{Total: total}
		if want > 0 && total > 0 {
			sb := v.em.Scrollback()
			first := max(total-want, 0)
			for i := first; i < total; i++ {
				s.Scrollback = append(s.Scrollback, rowFromUVLine(sb.Line(i)))
			}
			s.Bounds.Lines = total - first
		}
	}
	return s, nil
}

func (v *VT) cursorLocked() Cursor {
	pos := v.em.CursorPosition()
	style, blink := v.em.CursorStyle()
	return Cursor{X: pos.X, Y: pos.Y, Style: CursorStyle(style), Hidden: v.em.CursorHidden(), Blinking: blink}
}

// Restore implements [PaneBackend].
//
// A snapshot may have been written by another build or another backend, so
// nothing here trusts its shape: sizes are clamped, over-long rows are
// truncated, and a snapshot that cannot be made sense of comes back as an error
// — which is survivable, because the caller's fallback is a clean repaint from
// the PTY (ADR-001 §Consequences).
//
// The order matters and is not arbitrary:
//
//  1. size, so every later coordinate is in bounds;
//  2. the screen (alt or main), because switching screens clears the one it
//     switches to — doing it after painting would erase the paint;
//  3. modes, before the cells, so a mode that has a visible effect is already
//     in force;
//  4. scrollback, then the grid, then the cursor last, since painting moves it.
//
// Restore sets full damage, as the contract requires.
func (v *VT) Restore(s *Snapshot) error {
	if s == nil {
		return errors.New("pane: restore: nil snapshot")
	}
	if s.Cols < 1 || s.Rows < 1 {
		return fmt.Errorf("pane: restore: snapshot is %dx%d", s.Cols, s.Rows)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return ErrClosed
	}

	v.em.Resize(s.Cols, s.Rows)

	// 2. The screen. Written as escape sequences rather than poked in, because
	//    the emulator owns what switching screens means.
	if s.AltScreen != v.em.IsAltScreen() {
		seq := "\x1b[?1049l"
		if s.AltScreen {
			seq = "\x1b[?1049h"
		}
		if _, err := v.em.Write([]byte(seq)); err != nil {
			return fmt.Errorf("pane: restore: alt screen: %w", err)
		}
	}
	if _, err := v.em.Write([]byte("\x1b[2J")); err != nil {
		return fmt.Errorf("pane: restore: clear: %w", err)
	}

	// 3. Modes.
	if _, err := v.em.Write([]byte(modeSequences(s.Modes))); err != nil {
		return fmt.Errorf("pane: restore: modes: %w", err)
	}

	// 4a. Scrollback. Only the main screen has any, by construction above.
	v.em.ClearScrollback()
	if !s.AltScreen && len(s.Scrollback) > 0 {
		sb := v.em.Scrollback()
		for _, row := range s.Scrollback {
			sb.Push(uvLineFromRow(row, s.Cols))
		}
	}

	// 4b. The grid. A width-0 cell is the continuation half of its left
	//     neighbour and MUST NOT be painted: x/vt writes the placeholder itself
	//     when it is given the wide cell, and painting it directly would blank
	//     the wide cell it belongs to.
	for y, row := range s.Grid {
		if y >= s.Rows {
			break
		}
		for x, c := range row.Cells(s.Cols) {
			if c.Width == 0 && c.Content == "" {
				continue
			}
			uc := toUVCell(c)
			v.em.SetCell(x, y, &uc)
		}
	}

	// 4c. The cursor, last. CUP is 1-based.
	cur := s.Cursor
	if cur.X < 0 {
		cur.X = 0
	}
	if cur.Y < 0 {
		cur.Y = 0
	}
	cur.X = min(cur.X, s.Cols-1)
	cur.Y = min(cur.Y, s.Rows-1)
	seq := fmt.Sprintf("\x1b[%d;%dH", cur.Y+1, cur.X+1)
	seq += cursorStyleSequence(cur)
	if cur.Hidden {
		seq += "\x1b[?25l"
	} else {
		seq += "\x1b[?25h"
	}
	if _, err := v.em.Write([]byte(seq)); err != nil {
		return fmt.Errorf("pane: restore: cursor: %w", err)
	}

	v.meta.Lock()
	v.title = s.Title
	v.modes = s.Modes.clone()
	v.modes.CursorVisible = !cur.Hidden
	v.meta.Unlock()

	v.pending = append(v.pending[:0], Region{Width: s.Cols, Height: s.Rows})
	return nil
}

// Title returns the title the program last set (OSC 0/2), or "".
//
// This is not on [PaneBackend] — the seam deliberately carries the title only in
// a [Snapshot] — but the daemon's pane.state verb wants it without taking a
// snapshot, so VT offers it as an extra. Nothing in hv may require it of a
// backend.
func (v *VT) Title() string {
	v.meta.RLock()
	defer v.meta.RUnlock()
	return v.title
}

// Modes returns the tracked mode flags. Like [VT.Title], an extra, not contract.
func (v *VT) Modes() Modes {
	v.meta.RLock()
	defer v.meta.RUnlock()
	return v.modes.clone()
}

// Render returns the grid as a string with styles as ANSI sequences. Test and
// diagnostic helper; the renderer paints from Cell and Damage instead.
func (v *VT) Render() string { return v.em.Render() }

// Close implements [PaneBackend]. Idempotent. It closes the emulator's input
// pipe, which makes [VT.Input] return io.EOF and releases anything blocked in a
// Send*/Paste write.
func (v *VT) Close() error {
	v.mu.Lock()
	already := v.closed
	v.closed = true
	v.mu.Unlock()
	if already {
		return nil
	}
	return v.em.Close()
}

func (v *VT) isClosed() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.closed
}

// ErrClosed is returned by a backend method called after Close. Per the
// contract, a closed backend may error from every other method but must never
// panic.
var ErrClosed = errors.New("pane: backend is closed")

// clone copies m, including Extra, so a snapshot and the live backend never
// share a map.
func (m Modes) clone() Modes {
	out := m
	if m.Extra != nil {
		out.Extra = make(map[string]bool, len(m.Extra))
		for k, v := range m.Extra {
			out.Extra[k] = v
		}
	}
	return out
}

// modeSequences renders the modes a snapshot carries back into DECSET/DECRST,
// so that the emulator — not this adapter — decides what each one means.
//
// Only the modes [Modes] names are replayed. Mouse reporting is replayed as
// button-event tracking plus SGR encoding, which is what every agent TUI asks
// for and what hv can honestly reproduce from a single collapsed flag; a program
// that wanted any-event tracking re-asks for it on its first repaint.
func modeSequences(m Modes) string {
	var b strings.Builder
	set := func(mode int, on bool) {
		if on {
			fmt.Fprintf(&b, "\x1b[?%dh", mode)
		} else {
			fmt.Fprintf(&b, "\x1b[?%dl", mode)
		}
	}
	set(1, m.ApplicationCursorKeys)
	set(6, m.OriginMode)
	set(7, m.AutoWrap)
	set(66, m.ApplicationKeypad)
	set(1004, m.FocusEvents)
	set(2004, m.BracketedPaste)
	if m.MouseReporting {
		set(1002, true)
		set(1006, true)
	} else {
		set(1000, false)
		set(1002, false)
		set(1003, false)
	}
	if m.ReverseVideo {
		set(int(decModeReverseVideo), true)
	}
	return b.String()
}

// cursorStyleSequence renders DECSCUSR for a restored cursor.
func cursorStyleSequence(c Cursor) string {
	// DECSCUSR: 1/2 block, 3/4 underline, 5/6 bar; odd blinks, even is steady.
	base := 1
	switch c.Style {
	case CursorBlock:
		base = 1
	case CursorUnderline:
		base = 3
	case CursorBar:
		base = 5
	}
	if !c.Blinking {
		base++
	}
	return fmt.Sprintf("\x1b[%d q", base)
}

// fromUVCell converts an x/vt cell into hv's own type.
//
// x/vt's blank is uv.EmptyCell — a space of width 1, not a zero cell — and that
// distinction is carried through rather than normalised, because the snapshot
// round-trip is specified as byte-equal and collapsing blanks would make a
// restored grid differ from the one it came from.
func fromUVCell(c *uv.Cell) Cell {
	return Cell{
		Content: c.Content,
		Width:   c.Width,
		Style: Style{
			Fg:             fromUVColor(c.Style.Fg),
			Bg:             fromUVColor(c.Style.Bg),
			UnderlineColor: fromUVColor(c.Style.UnderlineColor),
			Underline:      Underline(c.Style.Underline),
			Attrs:          fromUVAttrs(c.Style.Attrs),
		},
		Link: Link{URL: c.Link.URL, Params: c.Link.Params},
	}
}

func toUVCell(c Cell) uv.Cell {
	return uv.Cell{
		Content: c.Content,
		Width:   c.Width,
		Style: uv.Style{
			Fg:             toUVColor(c.Style.Fg),
			Bg:             toUVColor(c.Style.Bg),
			UnderlineColor: toUVColor(c.Style.UnderlineColor),
			Underline:      ansi.Underline(c.Style.Underline),
			Attrs:          toUVAttrs(c.Style.Attrs),
		},
		Link: uv.Link{URL: c.Link.URL, Params: c.Link.Params},
	}
}

// fromUVAttrs maps x/vt's attribute bits onto hv's.
//
// They are not the same bitmask and must not be assumed to be: uv has
// AttrRapidBlink between AttrBlink and AttrReverse, which hv deliberately does
// not carry (pane.go puts blink rate out of contract), so every bit above it is
// shifted by one. Copying the uint8 across would have silently turned reverse
// video into blink.
func fromUVAttrs(a uint8) Attr {
	var out Attr
	for _, m := range attrMap {
		if a&m.uv != 0 {
			out |= m.hv
		}
	}
	return out
}

func toUVAttrs(a Attr) uint8 {
	var out uint8
	for _, m := range attrMap {
		if a&m.hv != 0 {
			out |= m.uv
		}
	}
	return out
}

var attrMap = []struct {
	hv Attr
	uv uint8
}{
	{AttrBold, uv.AttrBold},
	{AttrFaint, uv.AttrFaint},
	{AttrItalic, uv.AttrItalic},
	// Rapid blink collapses onto blink: losing the rate is in contract, losing
	// the blink is not.
	{AttrBlink, uv.AttrBlink},
	{AttrReverse, uv.AttrReverse},
	{AttrConceal, uv.AttrConceal},
	{AttrStrikethrough, uv.AttrStrikethrough},
}

// fromUVColor resolves an image/color.Color into hv's tagged [Color].
//
// This is the conversion pane.go's doc comment is about. x/vt hands out whatever
// the program produced: nil for "the terminal's default", ansi.BasicColor or
// ansi.IndexedColor for a palette entry, and an RGBA-ish value for truecolor.
// nil MUST stay [ColorDefault] — resolving it to black here would override the
// user's theme at paint time, which is the one thing the contract forbids.
func fromUVColor(c color.Color) Color {
	switch v := c.(type) {
	case nil:
		return Color{}
	case ansi.BasicColor:
		return Indexed(uint8(v))
	case ansi.IndexedColor:
		return Indexed(uint8(v))
	}
	r, g, b, _ := c.RGBA()
	return RGB(uint8(r>>8), uint8(g>>8), uint8(b>>8))
}

func toUVColor(c Color) color.Color {
	switch c.Kind {
	case ColorIndexed:
		// Palette entries 0-15 go back as a BasicColor rather than an
		// IndexedColor. Both name the same palette entry, but x/vt renders a
		// BasicColor as SGR 31 and an IndexedColor as SGR 38;5;1, and SGR 31 is
		// how every program hv hosts actually spells the sixteen base colours
		// (lipgloss and Bubble Tea included). Choosing it here is what makes the
		// 2a acceptance criterion — a byte-equal Render() after a snapshot round
		// trip — hold for real agent output.
		//
		// The cost is the other spelling: a program that wrote 38;5;3 gets 33
		// back. Same palette entry, same pixels, different bytes. [Color] is a
		// tagged union of default/indexed/RGB precisely because libghostty
		// cannot distinguish them either, and pane.go says equality here is wire
		// equality, not perceptual equality. See
		// TestVTSnapshotCollapsesLowIndexedColorSpellings.
		if c.Index < 16 {
			return ansi.BasicColor(c.Index)
		}
		return ansi.IndexedColor(c.Index)
	case ColorRGB:
		return color.RGBA{R: c.R, G: c.G, B: c.B, A: 0xff}
	default:
		return nil
	}
}

func rowFromUVLine(l uv.Line) Row {
	cells := make([]Cell, len(l))
	for i := range l {
		cells[i] = fromUVCell(&l[i])
	}
	return RowFromCells(cells)
}

func uvLineFromRow(r Row, cols int) uv.Line {
	cells := r.Cells(cols)
	out := make(uv.Line, len(cells))
	for i, c := range cells {
		out[i] = toUVCell(c)
	}
	return out
}
