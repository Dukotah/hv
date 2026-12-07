// Package pane defines the seam between hv and a VT emulator.
//
// ADR-001 chose pure-Go github.com/charmbracelet/x/vt as the only shipped
// backend, and required this seam anyway so that go.mitchellh.com/libghostty
// (cgo, Zig toolchain) can drop in later without touching hv's pane, layout or
// input code. Phase 2a therefore owns the *contract* and nothing else:
//
//   - This package implements NO emulator. [PaneBackend] is implemented in
//     Phase 2b (the x/vt adapter). [Fake] exists for other lanes' tests and is
//     explicitly not an emulator.
//   - This package imports neither x/vt nor libghostty, and must never do so.
//     That is not politeness, it is the test: if hv's types cannot describe a
//     cell without borrowing a backend's struct, the seam has already leaked.
//     It is also why the root go.mod is unchanged by this lane — x/vt is still
//     only a require of spike/pty-render, and 2b promotes it.
//
// The types here are deliberately the *intersection* of what both backends can
// produce, widened only where a lossy intersection would be visibly wrong:
//
//	x/vt                      | libghostty                    | pane
//	--------------------------|-------------------------------|---------------
//	uv.Cell{Content,Width}    | RenderStateRowCells graphemes | Cell
//	uv.Style{Fg,Bg,Attrs}     | RenderCellStyle + Palette     | Style
//	color.Color (any)         | ColorRGB + Has* flags         | Color (tagged)
//	uv.Link{URL,Params}       | OSC 8 state                   | Link
//	Cursor{Position,Style}    | RenderStateCursor             | Cursor
//	Damage (5 shapes)         | RenderStateDirty              | Region
//
// Color is the clearest case. x/vt hands out an image/color.Color, which can be
// anything; libghostty hands out a resolved RGB triple plus a "has value" flag
// and a 256-entry palette. Neither can represent the other, so [Color] is a
// tagged union of default / indexed / RGB, and the adapter does the resolving.
// Carrying color.Color here would have made the interface unimplementable by
// libghostty; carrying bare RGB would have thrown away "default foreground",
// which matters because the user's theme supplies it at paint time.
package pane

import "io"

// Attr is a bit in [Style].Attrs. These are the SGR attributes both backends
// report. Anything not listed here (blink rate, double-underline colour
// semantics, proportional spacing) is deliberately out of contract: a backend
// MAY drop it, and hv MUST NOT rely on it.
type Attr uint16

// Style attribute bits.
const (
	AttrBold Attr = 1 << iota
	AttrFaint
	AttrItalic
	AttrBlink
	AttrReverse
	AttrConceal
	AttrStrikethrough
)

// Underline is the underline style of a cell. Backends that cannot distinguish
// the decorative styles MUST report [UnderlineSingle] rather than [UnderlineNone]
// when any underline is set: losing the shape is acceptable, losing the
// underline is not.
type Underline uint8

// Underline styles.
const (
	UnderlineNone Underline = iota
	UnderlineSingle
	UnderlineDouble
	UnderlineCurly
	UnderlineDotted
	UnderlineDashed
)

// ColorKind tags a [Color].
type ColorKind uint8

// Colour kinds.
const (
	// ColorDefault means "whatever the renderer's default is". It is NOT black
	// and NOT white; a backend MAY NOT substitute a concrete colour for it,
	// because the user's theme resolves it at paint time.
	ColorDefault ColorKind = iota
	// ColorIndexed is a palette index 0-255. The palette itself is the
	// renderer's, not the backend's; a backend MAY NOT resolve an index to RGB
	// unless the program set that palette entry itself (OSC 4), in which case it
	// reports ColorRGB.
	ColorIndexed
	// ColorRGB is a direct colour.
	ColorRGB
)

// Color is a cell colour. The zero value is the renderer's default colour.
//
// A backend MAY NOT assume hv can render all three kinds faithfully, and hv MAY
// NOT assume a backend distinguishes indexed from RGB: x/vt reports whatever
// image/color.Color the program produced, while libghostty pre-resolves against
// its palette. Equality here is wire equality, not perceptual equality.
type Color struct {
	Kind  ColorKind `json:"k,omitempty"`
	Index uint8     `json:"i,omitempty"`
	R     uint8     `json:"r,omitempty"`
	G     uint8     `json:"g,omitempty"`
	B     uint8     `json:"b,omitempty"`
}

// Indexed returns a palette colour.
func Indexed(i uint8) Color { return Color{Kind: ColorIndexed, Index: i} }

// RGB returns a direct colour.
func RGB(r, g, b uint8) Color { return Color{Kind: ColorRGB, R: r, G: g, B: b} }

// Link is an OSC 8 hyperlink. Empty URL means no link. A backend that does not
// track OSC 8 MUST report the zero value, never a synthesised URL.
type Link struct {
	URL    string `json:"u,omitempty"`
	Params string `json:"p,omitempty"`
}

// Style is a cell's presentation.
type Style struct {
	Fg             Color     `json:"fg,omitempty"`
	Bg             Color     `json:"bg,omitempty"`
	UnderlineColor Color     `json:"uc,omitempty"`
	Underline      Underline `json:"ul,omitempty"`
	Attrs          Attr      `json:"at,omitempty"`
}

// Cell is one grid position.
//
// Content is a whole grapheme cluster, not a rune: both backends can place a
// base rune plus combining marks in one cell, and the Phase 0 corpus contains
// emoji with modifiers. Empty Content means a blank cell.
//
// Width is the cluster's monospace width: 1 normally, 2 for wide (CJK, most
// emoji), and 0 for the *continuation* position that a wide cluster occupies to
// its right. A reader MUST treat a 0-width cell as "the right half of my left
// neighbour" and MUST NOT paint it; a backend MUST NOT report a 0-width cell
// anywhere else.
type Cell struct {
	Content string `json:"c,omitempty"`
	Style   Style  `json:"s,omitempty"`
	Link    Link   `json:"l,omitempty"`
	Width   int    `json:"w,omitempty"`
}

// Region is a damaged rectangle in cell coordinates, origin top-left.
//
// x/vt reports five damage shapes (cell, rect, screen, move, scroll) and
// libghostty reports a dirty bitmask; both collapse to rectangles that MUST be
// repainted. The contract is one-directional and that direction matters:
//
//   - A backend MAY over-report (a whole-screen Region for a one-cell change is
//     a legal, merely wasteful, answer; a backend with no damage tracking at all
//     may always return the full screen).
//   - A backend MAY NOT under-report. A changed cell outside every returned
//     Region is a correctness bug, because hv will not repaint it.
//   - Regions MAY overlap and come in any order.
type Region struct {
	X      int `json:"x,omitempty"`
	Y      int `json:"y,omitempty"`
	Width  int `json:"w,omitempty"`
	Height int `json:"h,omitempty"`
}

// Empty reports whether the region covers nothing.
func (r Region) Empty() bool { return r.Width <= 0 || r.Height <= 0 }

// CursorStyle is the cursor's shape.
type CursorStyle uint8

// Cursor shapes.
const (
	CursorBlock CursorStyle = iota
	CursorUnderline
	CursorBar
)

// Cursor is the cursor's position and presentation.
//
// X and Y are viewport cell coordinates. When OffScreen is true the cursor is
// outside the visible viewport (scrolled away) and X/Y are undefined — this is
// libghostty's ViewportHasValue inverted, and x/vt adapters set it false.
type Cursor struct {
	X         int         `json:"x,omitempty"`
	Y         int         `json:"y,omitempty"`
	Style     CursorStyle `json:"st,omitempty"`
	Hidden    bool        `json:"h,omitempty"`
	Blinking  bool        `json:"b,omitempty"`
	OffScreen bool        `json:"off,omitempty"`
	Pen       Style       `json:"pen,omitempty"`
}

// KeyEvent is a key press on its way to the program in the pane.
//
// This type is a *carrier*, not an encoder. Turning a KeyEvent into the bytes a
// PTY wants is Phase 2d's job (its first commit, per the roadmap, so Phase 3's
// `respond`/`queue` can import it rather than hand-roll a second encoder), and
// the backend may do the encoding itself — x/vt's SendKeys does, libghostty's
// KeyEncoder does. hv MUST NOT encode keys here.
//
// Text is the literal text the key produces, when it produces any; Code names
// the key for non-text keys ("enter", "tab", "up", "f5", ...). Exactly one of
// them is normally set. The name set is 2d's to define: this lane deliberately
// leaves it unspecified beyond "a stable lowercase ASCII name".
type KeyEvent struct {
	Code  string `json:"code,omitempty"`
	Text  string `json:"text,omitempty"`
	Mods  Mods   `json:"mods,omitempty"`
	Press bool   `json:"press,omitempty"` // false = release; backends MAY ignore releases
}

// Mods are keyboard modifiers.
type Mods uint8

// Modifier bits.
const (
	ModShift Mods = 1 << iota
	ModAlt
	ModCtrl
	ModSuper
)

// MouseButton identifies a mouse button.
type MouseButton uint8

// Mouse buttons. WheelUp/Down are reported as presses of their own button, as
// both backends and SGR 1006 do.
const (
	MouseNone MouseButton = iota
	MouseLeft
	MouseMiddle
	MouseRight
	MouseWheelUp
	MouseWheelDown
	MouseWheelLeft
	MouseWheelRight
)

// MouseAction is what happened to the button.
type MouseAction uint8

// Mouse actions.
const (
	MousePress MouseAction = iota
	MouseRelease
	MouseMotion
)

// MouseEvent is a mouse event in pane-local cell coordinates.
//
// A backend MAY NOT assume the program wants it: whether mouse reporting is on
// at all is a mode the program sets, and the backend is the only thing that
// knows. SendMouse on a pane whose program has not enabled reporting MUST be a
// silent no-op, not an error and not a key press.
type MouseEvent struct {
	X      int         `json:"x,omitempty"`
	Y      int         `json:"y,omitempty"`
	Button MouseButton `json:"btn,omitempty"`
	Action MouseAction `json:"act,omitempty"`
	Mods   Mods        `json:"mods,omitempty"`
}

// PaneBackend is a VT emulator behind hv's own types.
//
// Lifetime: a PaneBackend is created by Phase 2b with a size, fed program output
// through [PaneBackend.Write], and read for paint by [PaneBackend.Cell] /
// [PaneBackend.Damage]. It owns no PTY, no process and no goroutine of its own;
// the pane owns those. It never writes to a file, so a backend is safe to create
// in a test.
//
// Concurrency: implementations MUST be safe for one writer and many concurrent
// readers (x/vt's SafeEmulator is exactly this). Callers MAY NOT assume more:
// two concurrent Writes are undefined.
//
// Blocking: only [PaneBackend.Input] reads and the Send*/Paste methods may
// block, and only because the input side is a pipe. See Input.
type PaneBackend interface {
	// Name identifies the implementation ("x/vt", "libghostty", "fake"). For
	// logs and for the snapshot's Backend field. Never switched on.
	Name() string

	// Write feeds program output (PTY bytes) into the emulator. It MUST consume
	// all of p and MUST NOT block on anything but its own lock: a backend that
	// blocks here stalls the pane's PTY reader and the agent stops rendering.
	//
	// A backend MAY NOT assume p is a whole escape sequence. Sequences split
	// across Writes are the normal case, and must be buffered internally.
	Write(p []byte) (int, error)

	// Resize changes the grid to cols x rows. Both are >= 1; a backend MAY
	// return an error for anything else but MUST NOT panic.
	//
	// A backend MAY NOT assume reflow: hv states no reflow policy here because
	// agent TUIs repaint on SIGWINCH, so what matters is not dropping the
	// resize, and 2b owns the policy. Resize MAY invalidate all damage; callers
	// treat a resize as full damage regardless of what Damage then returns.
	Resize(cols, rows int) error

	// Size returns the current grid size.
	Size() (cols, rows int)

	// Cell returns the cell at col,row and whether it is in bounds. Out of
	// bounds is (zero Cell, false) and MUST NOT be an error or a panic — paint
	// code races resize constantly.
	//
	// The returned Cell is a value: it MUST NOT alias backend-internal storage,
	// because the backend keeps mutating while hv paints. (x/vt's bare Emulator
	// hands out a *uv.Cell pointer into live storage; SafeEmulator clones it.
	// The adapter clones.)
	Cell(col, row int) (Cell, bool)

	// Cursor returns the cursor state.
	Cursor() Cursor

	// Damage returns and CLEARS the regions changed since the last call. It is a
	// drain, not a query: calling it twice in a row MUST return nothing the
	// second time. See [Region] for the over/under-report contract.
	Damage() []Region

	// AltScreen reports whether the program is on the alternate screen. Agent
	// TUIs live there, and 2b must not file alt-screen frames into scrollback,
	// so this is on the interface rather than inferred from mode flags.
	AltScreen() bool

	// Input is the stream of bytes the pane must write to its PTY: the encoded
	// result of SendKey/SendMouse/Paste, plus any device reports the program
	// asked for (DA, DSR, OSC colour queries) which the BACKEND answers, not hv.
	//
	// The caller MUST drain Input continuously for the pane's whole life. This
	// is the one blocking method family: x/vt's SendKeys writes into an
	// unbuffered pipe, so SendKey blocks until the drain reads. A pane that
	// stops draining deadlocks its own input.
	//
	// Input is valid until Close and MUST return io.EOF after it.
	Input() io.Reader

	// SendKey delivers a key press. Encoding is the backend's (see [KeyEvent]).
	// A backend MAY NOT assume it can reject an unknown Code by erroring in a
	// way that loses user input; unknown keys MUST be dropped silently and
	// reported nowhere but a log.
	SendKey(KeyEvent) error

	// SendMouse delivers a mouse event, or drops it if the program has not
	// enabled reporting. See [MouseEvent].
	SendMouse(MouseEvent) error

	// Paste delivers pasted text. The backend MUST wrap it in bracketed-paste
	// markers when the program enabled DECSET 2004, and MUST NOT otherwise.
	//
	// This method is the ADR-001 correctness gate: a multi-line paste must
	// arrive as ONE multi-line prompt, unsubmitted. A backend that splits on
	// newlines, or strips the brackets, fails the gate and may not ship.
	Paste(text []byte) error

	// Snapshot captures enough state to repaint the pane on reattach. See
	// [Snapshot]. A backend MAY NOT return a snapshot that aliases its live
	// grid, and MAY NOT block Write for longer than a grid copy.
	Snapshot() (*Snapshot, error)

	// Restore repaints the backend from a snapshot, replacing current state.
	//
	// A backend MAY NOT assume the snapshot came from itself, or from its own
	// version: a Snapshot carries whatever an older hv wrote. It MUST either
	// restore faithfully or return an error — and an error is survivable, since
	// the caller's fallback is a clean repaint from the PTY (ADR-001's
	// "unknown version => clean repaint" rule). Restore MUST set full damage.
	Restore(*Snapshot) error

	// Close releases the backend. Idempotent. After Close every other method
	// MAY return an error, but MUST NOT panic.
	Close() error
}
