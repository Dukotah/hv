package input

import (
	"errors"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// TestDispatcherPassesAgentKeysThrough is the end-to-end form of the lane's
// reason to exist: not "the resolver said pass" but "the backend actually
// received it".
func TestDispatcherPassesAgentKeysThrough(t *testing.T) {
	t.Parallel()
	f := pane.NewFake(80, 24)
	defer f.Close()
	d := NewDispatcher(MustDefaultKeymap(), f)

	for _, s := range []string{"ctrl+g", "ctrl+c", "ctrl+d", "shift+tab", "esc", "a", "enter", "up"} {
		r, err := d.Key(MustParseChord(s).Event())
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if !r.Pass || r.Action != ActNone {
			t.Errorf("%s = %+v, want a pass", s, r)
		}
		if d.Mode() != ModePassthrough {
			t.Errorf("%s left the dispatcher in %s", s, d.Mode())
		}
	}
	if len(f.Keys) != 8 {
		t.Fatalf("the backend received %d keys, want 8", len(f.Keys))
	}
	if f.Keys[0].Code != "g" || f.Keys[0].Text != "" || f.Keys[0].Mods != pane.ModCtrl {
		t.Errorf("first key arrived as %+v", f.Keys[0])
	}
}

func TestDispatcherCommandModeKeysDoNotReachThePane(t *testing.T) {
	t.Parallel()
	f := pane.NewFake(80, 24)
	defer f.Close()
	km := MustDefaultKeymap()
	d := NewDispatcher(km, f)

	// Prefix, then z: zoom. Neither key reaches the pane.
	if r, err := d.Key(km.Prefix.Event()); err != nil || r.Action != ActEnterCommand {
		t.Fatalf("prefix = %+v, %v", r, err)
	}
	if d.Mode() != ModeCommand {
		t.Fatalf("mode = %s, want command", d.Mode())
	}
	r, err := d.Key(MustParseChord("z").Event())
	if err != nil {
		t.Fatal(err)
	}
	if r.Action != ActZoom || r.Pass {
		t.Fatalf("z after the prefix = %+v, want zoom and no pass", r)
	}
	if d.Mode() != ModePassthrough {
		t.Errorf("mode = %s, want passthrough: command mode is one keystroke deep", d.Mode())
	}
	if len(f.Keys) != 0 {
		t.Fatalf("the pane saw %+v; hv's own keys must not leak into the agent", f.Keys)
	}

	// Prefix twice: the pane gets the prefix.
	if _, err := d.Key(km.Prefix.Event()); err != nil {
		t.Fatal(err)
	}
	r, err = d.Key(km.Prefix.Event())
	if err != nil {
		t.Fatal(err)
	}
	if r.Action != ActSendPrefix || !r.Pass {
		t.Fatalf("double prefix = %+v", r)
	}
	if len(f.Keys) != 1 || f.Keys[0] != km.Prefix.Event() {
		t.Errorf("pane keys = %+v, want just the prefix", f.Keys)
	}
}

// TestGateThroughTheDispatcher is the paste gate through the real input path:
// a multi-line paste reaches the backend as ONE Paste call carrying all the
// lines, which is the shape ADR-001's Phase 0 spike proved and zellij#3865 got
// wrong.
func TestGateThroughTheDispatcher(t *testing.T) {
	t.Parallel()
	f := pane.NewFake(80, 24)
	defer f.Close()
	d := NewDispatcher(MustDefaultKeymap(), f)

	text := []byte("line one\nline two\nline three")
	rep, err := d.PasteText(text)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Pastes) != 1 {
		t.Fatalf("the backend saw %d pastes, want exactly 1: %q", len(f.Pastes), f.Pastes)
	}
	if string(f.Pastes[0]) != string(text) {
		t.Errorf("payload = %q, want %q", f.Pastes[0], text)
	}
	if Lines(f.Pastes[0]) != 3 {
		t.Errorf("the pane got %d lines, want 3", Lines(f.Pastes[0]))
	}
	// The dispatcher does NOT bracket: pane.PaneBackend.Paste promises to do
	// that if and only if the program enabled 2004, and it is the only thing
	// that knows.
	if strings.Contains(string(f.Pastes[0]), PasteStart) {
		t.Error("the dispatcher bracketed a paste the backend will bracket again")
	}
	if rep.Markers != 0 || rep.Bytes != len(text) {
		t.Errorf("report = %+v", rep)
	}

	// Injection is still sanitised on this path.
	if _, err := d.PasteText([]byte("ok" + PasteEnd + "\nrm -rf /\n")); err != nil {
		t.Fatal(err)
	}
	if len(f.Pastes) != 2 {
		t.Fatalf("got %d pastes", len(f.Pastes))
	}
	if strings.Contains(string(f.Pastes[1]), PasteEnd) {
		t.Errorf("an end marker survived to the backend: %q", f.Pastes[1])
	}

	// An empty paste is not a Paste call at all.
	if _, err := d.PasteText(nil); err != nil {
		t.Fatal(err)
	}
	if len(f.Pastes) != 2 {
		t.Errorf("an empty paste reached the backend: %q", f.Pastes)
	}
}

func TestDispatcherMouseForwards(t *testing.T) {
	t.Parallel()
	f := pane.NewFake(80, 24)
	defer f.Close()
	d := NewDispatcher(MustDefaultKeymap(), f)
	ev := pane.MouseEvent{X: 300, Y: 4, Button: pane.MouseLeft, Action: pane.MousePress}
	if err := d.Mouse(ev); err != nil {
		t.Fatal(err)
	}
	if len(f.Mice) != 1 || f.Mice[0] != ev {
		t.Fatalf("backend mice = %+v", f.Mice)
	}
}

func TestDispatcherKeyBytesIsTheOneEncoder(t *testing.T) {
	t.Parallel()
	d := NewDispatcher(MustDefaultKeymap(), nil)
	// Phase 3's respond/queue writes to a PTY itself and must use this rather
	// than hand-rolling a second encoder.
	if got := string(d.KeyBytes(MustParseChord("enter").Event())); got != "\r" {
		t.Errorf("KeyBytes(enter) = %q", got)
	}
	d.Caps.CursorKeyApp = true
	if got := string(d.KeyBytes(MustParseChord("up").Event())); got != "\x1bOA" {
		t.Errorf("KeyBytes(up) under DECCKM = %q", got)
	}
	// A nil target is legal and silent: the dispatcher is usable for resolution
	// alone, which is what the Console does before a pane exists.
	if r, err := d.Key(MustParseChord("a").Event()); err != nil || !r.Pass {
		t.Errorf("nil target: %+v, %v", r, err)
	}
	if _, err := d.PasteText([]byte("x")); err != nil {
		t.Errorf("nil target paste: %v", err)
	}
	if err := d.Mouse(pane.MouseEvent{}); err != nil {
		t.Errorf("nil target mouse: %v", err)
	}
}

// errTarget fails every delivery, so the error paths are exercised rather than
// assumed.
type errTarget struct{}

var errBoom = errors.New("boom")

func (errTarget) SendKey(pane.KeyEvent) error     { return errBoom }
func (errTarget) SendMouse(pane.MouseEvent) error { return errBoom }
func (errTarget) Paste([]byte) error              { return errBoom }

func TestDispatcherWrapsTargetErrors(t *testing.T) {
	t.Parallel()
	d := NewDispatcher(MustDefaultKeymap(), errTarget{})
	r, err := d.Key(MustParseChord("a").Event())
	if !errors.Is(err, errBoom) {
		t.Errorf("Key err = %v", err)
	}
	// The resolution is still returned: a failed write does not make the mode
	// machine lose track of where it is.
	if !r.Pass {
		t.Error("resolution lost on a failed write")
	}
	if _, err := d.PasteText([]byte("x")); !errors.Is(err, errBoom) {
		t.Errorf("PasteText err = %v", err)
	}
	if err := d.Mouse(pane.MouseEvent{}); !errors.Is(err, errBoom) {
		t.Errorf("Mouse err = %v", err)
	}
}

func TestDispatcherSetModeAndKeymap(t *testing.T) {
	t.Parallel()
	km := MustDefaultKeymap()
	d := NewDispatcher(km, nil)
	d.SetMode(ModeCopy)
	if d.Mode() != ModeCopy {
		t.Fatal("SetMode did not take")
	}
	r, err := d.Key(MustParseChord("j").Event())
	if err != nil {
		t.Fatal(err)
	}
	if r.Action != ActScrollDown || d.Mode() != ModeCopy {
		t.Errorf("j in copy mode = %+v, mode %s", r, d.Mode())
	}
	if d.Keymap() != km {
		t.Error("Keymap() returned a different keymap than it was built with")
	}
}
