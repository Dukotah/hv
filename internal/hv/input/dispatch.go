package input

import (
	"fmt"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// Target is the part of [pane.PaneBackend] a dispatcher needs. Declaring the
// subset here rather than taking a whole PaneBackend is what keeps this package
// pure: a test target is three methods, not an emulator, and nothing in this
// file can accidentally start painting.
//
// [pane.PaneBackend] satisfies it, as does pane.Fake.
type Target interface {
	SendKey(pane.KeyEvent) error
	SendMouse(pane.MouseEvent) error
	Paste([]byte) error
}

var _ Target = (pane.PaneBackend)(nil)

// Dispatcher is the input state machine for one focused pane: it holds the
// current [Mode] and routes each event either to an hv action or to the pane.
//
// It is the only stateful thing in this package, and the state is one Mode. It
// is NOT goroutine-safe: input for a pane arrives on one goroutine, and adding
// a mutex here would invite callers to believe two keyboards are supported.
type Dispatcher struct {
	keymap *Keymap
	target Target
	mode   Mode

	// Caps is what the pane's program advertised. It only matters to
	// [Dispatcher.KeyBytes]; the pane path goes through the backend, which does
	// its own encoding per [pane.KeyEvent]'s contract.
	Caps Caps

	// Paste controls sanitising on [Dispatcher.Paste]. Bracketed is ignored
	// there and forced off — see that method for why.
	Paste PasteOptions
}

// NewDispatcher returns a dispatcher in [ModePassthrough], which is where a
// pane starts and where it spends its life.
func NewDispatcher(km *Keymap, t Target) *Dispatcher {
	return &Dispatcher{keymap: km, target: t, mode: ModePassthrough}
}

// Mode reports the current mode. The status bar reads this: a user in command
// mode must be able to see that their next keystroke is not going to the agent.
func (d *Dispatcher) Mode() Mode { return d.mode }

// SetMode forces the mode, for the Console to drop a pane back to passthrough
// when focus moves.
func (d *Dispatcher) SetMode(m Mode) { d.mode = m }

// Keymap returns the keymap, so the help overlay can render from the same table
// the dispatcher resolves against.
func (d *Dispatcher) Keymap() *Keymap { return d.keymap }

// Key routes one key press.
//
// When the resolution says Pass, the key is handed to the pane via
// [Target.SendKey] and the returned Resolution has [ActNone]: there is nothing
// for the caller to do. Otherwise the key was hv's and the caller performs the
// action.
//
// The prefix-sent-literally case both passes AND reports [ActSendPrefix], so a
// caller can log it; the key has already been delivered.
func (d *Dispatcher) Key(ev pane.KeyEvent) (Resolution, error) {
	r := d.keymap.ResolveKey(d.mode, ev)
	d.mode = r.Next
	if !r.Pass {
		return r, nil
	}
	if d.target == nil {
		return r, nil
	}
	if err := d.target.SendKey(ev); err != nil {
		return r, fmt.Errorf("input: send key %s: %w", r.Key, err)
	}
	return r, nil
}

// KeyBytes is the encoded form of a key for a caller that writes to a PTY
// itself rather than through a backend: Phase 3's respond/queue.
//
// It exists so that path imports this encoder instead of hand-rolling a second
// one (ROADMAP 2d risk 1). It does not consult the mode, because typing into a
// pane programmatically is not a user pressing a key.
func (d *Dispatcher) KeyBytes(ev pane.KeyEvent) []byte { return EncodeKey(ev, d.Caps) }

// Mouse forwards a mouse event to the pane.
//
// It does not resolve against the keymap: hv's own mouse gestures (focus on
// click, drag a split) are decided by the layout from pane geometry, not by
// this table, and a mouse event that reaches a pane is one the layout already
// decided belongs to it. [pane.MouseEvent] makes this a silent no-op when the
// program never enabled reporting, which is the backend's job to know.
func (d *Dispatcher) Mouse(ev pane.MouseEvent) error {
	if d.target == nil {
		return nil
	}
	if err := d.target.SendMouse(ev); err != nil {
		return fmt.Errorf("input: send mouse: %w", err)
	}
	return nil
}

// PasteText sanitises and delivers a paste in ONE call to [Target.Paste].
//
// # Why Bracketed is forced off here
//
// [pane.PaneBackend.Paste] already promises to wrap the text in bracketed-paste
// markers when the program enabled DECSET 2004, and only then. The backend is
// the only thing that knows whether 2004 is set, so adding markers here would
// either double-bracket or bracket against the program's wishes. This method
// therefore does the half the backend cannot do — the sanitising and the cap —
// and leaves the markers to the backend.
//
// The gate still holds through this path and is asserted through it
// (TestGateThroughTheDispatcher): ONE call to Paste with the whole multi-line
// payload, never one call per line.
func (d *Dispatcher) PasteText(text []byte) (PasteReport, error) {
	opt := d.Paste
	opt.Bracketed = false
	payload, rep := EncodePaste(text, opt)
	if len(payload) == 0 {
		return rep, nil
	}
	if d.target == nil {
		return rep, nil
	}
	if err := d.target.Paste(payload); err != nil {
		return rep, fmt.Errorf("input: paste %d bytes: %w", len(payload), err)
	}
	return rep, nil
}
