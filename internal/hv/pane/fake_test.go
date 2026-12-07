package pane

import (
	"errors"
	"io"
	"reflect"
	"testing"
)

func TestFakeSatisfiesContract(t *testing.T) {
	t.Parallel()
	f := NewFake(10, 4)
	defer f.Close()

	if f.Name() != "fake" {
		t.Fatalf("Name = %q", f.Name())
	}
	if c, r := f.Size(); c != 10 || r != 4 {
		t.Fatalf("Size = %dx%d", c, r)
	}

	// Cell out of bounds is (zero, false), never a panic.
	for _, p := range [][2]int{{-1, 0}, {0, -1}, {10, 0}, {0, 4}} {
		if c, ok := f.Cell(p[0], p[1]); ok || c != (Cell{}) {
			t.Fatalf("Cell%v = %+v,%v; want zero,false", p, c, ok)
		}
	}

	// Damage drains.
	f.SetCell(1, 1, Cell{Content: "a", Width: 1})
	if d := f.Damage(); len(d) != 1 {
		t.Fatalf("damage = %+v", d)
	}
	if d := f.Damage(); len(d) != 0 {
		t.Fatalf("Damage did not drain: %+v", d)
	}

	// Resize reports full damage.
	if err := f.Resize(20, 5); err != nil {
		t.Fatal(err)
	}
	d := f.Damage()
	if len(d) != 1 || d[0] != (Region{Width: 20, Height: 5}) {
		t.Fatalf("resize damage = %+v", d)
	}
	if err := f.Resize(0, 5); err == nil {
		t.Fatal("expected an error for a zero-width resize")
	}
}

func TestFakePasteIsNotSplit(t *testing.T) {
	t.Parallel()
	f := NewFake(80, 24)
	defer f.Close()
	text := []byte("line one\nline two\nline three")
	if err := f.Paste(text); err != nil {
		t.Fatal(err)
	}
	if len(f.Pastes) != 1 {
		t.Fatalf("a multi-line paste became %d pastes; this is the ADR-001 gate", len(f.Pastes))
	}
	if string(f.Pastes[0]) != string(text) {
		t.Fatalf("paste mangled: %q", f.Pastes[0])
	}
}

func TestFakeSnapshotRestore(t *testing.T) {
	t.Parallel()
	f := NewFake(6, 2)
	defer f.Close()
	f.SetCell(0, 0, Cell{Content: "世", Width: 2})
	f.SetCell(2, 0, Cell{Content: "x", Width: 1, Style: Style{Attrs: AttrBold}})
	f.SetCursor(Cursor{X: 2, Y: 0})
	f.SetTitle("t")
	f.SetAltScreen(true)

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeSnapshot(enc)
	if err != nil {
		t.Fatal(err)
	}

	g := NewFake(1, 1)
	defer g.Close()
	if err := g.Restore(dec); err != nil {
		t.Fatal(err)
	}
	gs, err := g.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Version, gs.Version = 0, 0
	if !reflect.DeepEqual(gs, snap) {
		t.Fatalf("restore lost state:\n got %+v\nwant %+v", gs, snap)
	}
	// Restore must set full damage.
	d := g.Damage()
	if len(d) != 1 || d[0] != (Region{Width: 6, Height: 2}) {
		t.Fatalf("restore damage = %+v", d)
	}
}

func TestFakeInjectedFailures(t *testing.T) {
	t.Parallel()
	f := NewFake(2, 2)
	defer f.Close()
	f.FailSnapshot, f.FailRestore, f.FailResize = true, true, true
	if _, err := f.Snapshot(); !errors.Is(err, ErrFake) {
		t.Fatalf("Snapshot err = %v", err)
	}
	if err := f.Restore(&Snapshot{}); !errors.Is(err, ErrFake) {
		t.Fatalf("Restore err = %v", err)
	}
	if err := f.Resize(3, 3); !errors.Is(err, ErrFake) {
		t.Fatalf("Resize err = %v", err)
	}
	f.FailRestore = false
	if err := f.Restore(nil); err == nil {
		t.Fatal("expected an error restoring nil")
	}
}

func TestFakeInputAndClose(t *testing.T) {
	t.Parallel()
	f := NewFake(2, 2)
	go func() { _ = f.PushInput([]byte("hi")); _ = f.Close() }()
	got, err := io.ReadAll(f.Input())
	if err != nil {
		t.Fatalf("read input: %v", err)
	}
	if string(got) != "hi" {
		t.Fatalf("input = %q", got)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
}
