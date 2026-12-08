package pane

import (
	"errors"
	"io"
	"reflect"
	"testing"
)

// This file extracts the [PaneBackend] contract into one harness and runs every
// backend through it.
//
// fake_test.go had no reusable helper — its tests call [Fake]'s test-only
// setters directly, which no real backend has — so the contract was in practice
// only ever asserted against the test double. That is exactly backwards: the
// double is the one implementation that cannot be wrong in production. The
// harness below asserts only what pane.go's doc comments actually promise, using
// nothing but the interface, so [Fake] and [VT] are held to the same bar and so
// a third backend (libghostty, per ADR-001) inherits the suite by adding one
// line to backends.
//
// Anything a backend can only satisfy with a real emulator — bracketed paste
// mode, alt screen entry, damage from parsed output — is in vt_test.go, because
// asserting it here would mean asserting it of [Fake], which parses nothing.

// backendFactory builds a backend of a given size, plus the "paint" callback a
// test uses to make something change. The callback exists because the contract
// has no way to put content in a pane: [Fake] takes SetCell, [VT] takes escape
// sequences, and the harness must not care which.
type backendFactory struct {
	name string
	new  func(cols, rows int) PaneBackend
	// paint makes a visible change at col,row and returns false if it cannot.
	paint func(b PaneBackend, col, row int, text string)
}

func backends() []backendFactory {
	return []backendFactory{
		{
			name: "fake",
			new:  func(cols, rows int) PaneBackend { return NewFake(cols, rows) },
			paint: func(b PaneBackend, col, row int, text string) {
				b.(*Fake).SetCell(col, row, Cell{Content: text, Width: 1})
			},
		},
		{
			name: "x/vt",
			new:  func(cols, rows int) PaneBackend { return NewVT(cols, rows, 0) },
			paint: func(b PaneBackend, col, row int, text string) {
				// CUP then the text: the only way into a real emulator.
				writeSeq(b, "\x1b["+itoa(row+1)+";"+itoa(col+1)+"H"+text)
			},
		},
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func writeSeq(b PaneBackend, s string) {
	if _, err := b.Write([]byte(s)); err != nil {
		panic(err)
	}
}

// TestPaneBackendContract runs every backend through the contract in pane.go.
func TestPaneBackendContract(t *testing.T) {
	t.Parallel()
	for _, f := range backends() {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			t.Run("Name", func(t *testing.T) {
				b := f.new(10, 4)
				defer b.Close()
				if b.Name() == "" {
					t.Fatal("Name must identify the implementation")
				}
			})
			t.Run("Size", func(t *testing.T) { contractSize(t, f) })
			t.Run("CellOutOfBounds", func(t *testing.T) { contractCellOutOfBounds(t, f) })
			t.Run("CellIsNotAliased", func(t *testing.T) { contractCellNotAliased(t, f) })
			t.Run("DamageDrains", func(t *testing.T) { contractDamageDrains(t, f) })
			t.Run("DamageCoversEveryChange", func(t *testing.T) { contractDamageCovers(t, f) })
			t.Run("ResizeRejectsZero", func(t *testing.T) { contractResizeRejectsZero(t, f) })
			t.Run("ResizeIsFullDamage", func(t *testing.T) { contractResizeFullDamage(t, f) })
			t.Run("PasteIsNotSplit", func(t *testing.T) { contractPasteNotSplit(t, f) })
			t.Run("SnapshotRoundTrip", func(t *testing.T) { contractSnapshotRoundTrip(t, f) })
			t.Run("RestoreIsFullDamage", func(t *testing.T) { contractRestoreFullDamage(t, f) })
			t.Run("RestoreRejectsNil", func(t *testing.T) { contractRestoreRejectsNil(t, f) })
			t.Run("CloseIsIdempotent", func(t *testing.T) { contractCloseIdempotent(t, f) })
			t.Run("InputEOFsAfterClose", func(t *testing.T) { contractInputEOF(t, f) })
			t.Run("NoPanicAfterClose", func(t *testing.T) { contractNoPanicAfterClose(t, f) })
		})
	}
}

func contractSize(t *testing.T, f backendFactory) {
	b := f.new(10, 4)
	defer b.Close()
	if c, r := b.Size(); c != 10 || r != 4 {
		t.Fatalf("Size = %dx%d, want 10x4", c, r)
	}
	if err := b.Resize(20, 5); err != nil {
		t.Fatal(err)
	}
	if c, r := b.Size(); c != 20 || r != 5 {
		t.Fatalf("Size after resize = %dx%d, want 20x5", c, r)
	}
}

// contractCellOutOfBounds pins "out of bounds is (zero Cell, false) and MUST NOT
// be an error or a panic — paint code races resize constantly".
func contractCellOutOfBounds(t *testing.T, f backendFactory) {
	b := f.new(10, 4)
	defer b.Close()
	for _, p := range [][2]int{{-1, 0}, {0, -1}, {-1, -1}, {10, 0}, {0, 4}, {1 << 20, 1 << 20}} {
		c, ok := b.Cell(p[0], p[1])
		if ok || c != (Cell{}) {
			t.Fatalf("Cell%v = %+v,%v; want zero,false", p, c, ok)
		}
	}
}

// contractCellNotAliased pins "The returned Cell is a value: it MUST NOT alias
// backend-internal storage, because the backend keeps mutating while hv paints."
func contractCellNotAliased(t *testing.T, f backendFactory) {
	b := f.new(10, 4)
	defer b.Close()
	f.paint(b, 1, 1, "a")
	first, ok := b.Cell(1, 1)
	if !ok || first.Content != "a" {
		t.Fatalf("Cell(1,1) = %+v,%v after painting %q", first, ok, "a")
	}
	f.paint(b, 1, 1, "b")
	if first.Content != "a" {
		t.Fatalf("the Cell returned earlier changed to %q: it aliases live storage", first.Content)
	}
	if now, _ := b.Cell(1, 1); now.Content != "b" {
		t.Fatalf("Cell(1,1) = %q after repainting, want %q", now.Content, "b")
	}
}

// contractDamageDrains pins "It is a drain, not a query: calling it twice in a
// row MUST return nothing the second time."
func contractDamageDrains(t *testing.T, f backendFactory) {
	b := f.new(10, 4)
	defer b.Close()
	b.Damage() // clear whatever construction produced
	f.paint(b, 2, 2, "x")
	if d := b.Damage(); len(d) == 0 {
		t.Fatal("Damage reported nothing after a change")
	}
	if d := b.Damage(); len(d) != 0 {
		t.Fatalf("Damage did not drain: %+v", d)
	}
}

// contractDamageCovers pins the one-directional half of the [Region] contract:
// over-reporting is legal, under-reporting is a correctness bug. Every cell the
// test changed must fall inside some returned region.
func contractDamageCovers(t *testing.T, f backendFactory) {
	b := f.new(20, 6)
	defer b.Close()
	b.Damage()
	changed := [][2]int{{0, 0}, {5, 1}, {19, 5}}
	for _, p := range changed {
		f.paint(b, p[0], p[1], "z")
	}
	regions := b.Damage()
	for _, p := range changed {
		if !covered(regions, p[0], p[1]) {
			t.Fatalf("cell %v changed but no region covers it: %+v", p, regions)
		}
	}
	for _, r := range regions {
		if r.Empty() {
			t.Fatalf("Damage returned an empty region: %+v", regions)
		}
	}
}

func covered(regions []Region, x, y int) bool {
	for _, r := range regions {
		if x >= r.X && x < r.X+r.Width && y >= r.Y && y < r.Y+r.Height {
			return true
		}
	}
	return false
}

func contractResizeRejectsZero(t *testing.T, f backendFactory) {
	b := f.new(10, 4)
	defer b.Close()
	for _, s := range [][2]int{{0, 5}, {5, 0}, {-1, 5}, {5, -1}} {
		if err := b.Resize(s[0], s[1]); err == nil {
			t.Fatalf("Resize%v = nil; the contract says both are >= 1", s)
		}
	}
	if c, r := b.Size(); c != 10 || r != 4 {
		t.Fatalf("a rejected resize changed the size to %dx%d", c, r)
	}
}

// contractResizeFullDamage pins "callers treat a resize as full damage
// regardless of what Damage then returns" from the producing side: a backend
// that reports nothing after a resize leaves a renderer painting a stale grid.
func contractResizeFullDamage(t *testing.T, f backendFactory) {
	b := f.new(10, 4)
	defer b.Close()
	b.Damage()
	if err := b.Resize(30, 8); err != nil {
		t.Fatal(err)
	}
	regions := b.Damage()
	for y := 0; y < 8; y++ {
		for x := 0; x < 30; x++ {
			if !covered(regions, x, y) {
				t.Fatalf("resize to 30x8 left cell (%d,%d) unreported: %+v", x, y, regions)
			}
		}
	}
}

// contractPasteNotSplit is the ADR-001 gate at the interface level.
//
// What it can assert of every backend is the shape: one call accepts multi-line
// text, and the text reaches the input side CONTIGUOUSLY — not re-chunked, not
// reordered, not split across newlines into separate writes. zellij#3865 is the
// splitting bug, and splitting is visible here without knowing anything about
// bracketed paste.
//
// Whether the paste is wrapped in ESC[200~ / ESC[201~ depends on the program
// having set DECSET 2004, which only a real emulator can know, so that half is
// asserted in TestVTPasteIsBracketedOnlyWhenTheProgramAskedFor It, and
// end-to-end against real Claude Code in gate_test.go.
func contractPasteNotSplit(t *testing.T, f backendFactory) {
	b := f.new(80, 24)
	text := []byte("line one\nline two\nline three")

	// Paste may block on the input pipe until the drain reads, exactly as
	// [PaneBackend.Input] documents, so the drain comes first.
	read := make(chan []byte, 1)
	go func() {
		got, _ := io.ReadAll(b.Input())
		read <- got
	}()
	if err := b.Paste(text); err != nil {
		t.Fatalf("Paste(%q) = %v", text, err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	got := <-read

	if f.name == "fake" {
		// Fake records rather than encodes; fake_test.go asserts the recording.
		return
	}
	if indexOf(string(got), string(text)) < 0 {
		t.Fatalf("the pasted text did not arrive contiguously: got %q, want %q inside it", got, text)
	}
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// contractSnapshotRoundTrip pins "Restore(Snapshot()) must produce an identical
// rendered grid, cursor position and scrollback offset", through the real
// versioned codec rather than by passing the struct along in memory — a
// snapshot's whole reason to exist is that it crossed a socket.
func contractSnapshotRoundTrip(t *testing.T, f backendFactory) {
	b := f.new(8, 3)
	defer b.Close()
	f.paint(b, 0, 0, "ok")
	f.paint(b, 3, 1, "x")

	snap, err := b.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Backend != b.Name() {
		t.Fatalf("Snapshot.Backend = %q, want %q", snap.Backend, b.Name())
	}
	enc, err := EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeSnapshot(enc)
	if err != nil {
		t.Fatal(err)
	}

	// Restored into a differently sized backend, because reattach is exactly
	// that: a fresh client with its own idea of the size.
	g := f.new(2, 2)
	defer g.Close()
	if err := g.Restore(dec); err != nil {
		t.Fatal(err)
	}
	if c, r := g.Size(); c != snap.Cols || r != snap.Rows {
		t.Fatalf("Restore left the size at %dx%d, want %dx%d", c, r, snap.Cols, snap.Rows)
	}
	again, err := g.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Version, again.Version = 0, 0
	if !reflect.DeepEqual(again.Grid, snap.Grid) {
		t.Fatalf("restore lost grid state:\n got %+v\nwant %+v", again.Grid, snap.Grid)
	}
	if again.Cursor != snap.Cursor {
		t.Fatalf("restore lost the cursor: got %+v want %+v", again.Cursor, snap.Cursor)
	}
	if again.AltScreen != snap.AltScreen {
		t.Fatalf("restore lost alt-screen state: got %v want %v", again.AltScreen, snap.AltScreen)
	}
}

// contractRestoreFullDamage pins "Restore MUST set full damage."
func contractRestoreFullDamage(t *testing.T, f backendFactory) {
	b := f.new(6, 2)
	defer b.Close()
	snap, err := b.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	g := f.new(6, 2)
	defer g.Close()
	g.Damage()
	if err := g.Restore(snap); err != nil {
		t.Fatal(err)
	}
	regions := g.Damage()
	for y := 0; y < 2; y++ {
		for x := 0; x < 6; x++ {
			if !covered(regions, x, y) {
				t.Fatalf("Restore left cell (%d,%d) unreported: %+v", x, y, regions)
			}
		}
	}
}

func contractRestoreRejectsNil(t *testing.T, f backendFactory) {
	b := f.new(4, 2)
	defer b.Close()
	if err := b.Restore(nil); err == nil {
		t.Fatal("Restore(nil) = nil; it must be an error, not a panic and not a silent no-op")
	}
}

func contractCloseIdempotent(t *testing.T, f backendFactory) {
	b := f.new(4, 2)
	if err := b.Close(); err != nil {
		t.Fatalf("first Close = %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close = %v; Close must be idempotent", err)
	}
}

// contractInputEOF pins "Input is valid until Close and MUST return io.EOF after it."
func contractInputEOF(t *testing.T, f backendFactory) {
	b := f.new(4, 2)
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(b.Input())
		done <- err
	}()
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading Input after Close = %v, want EOF", err)
	}
}

// contractNoPanicAfterClose pins "After Close every other method MAY return an
// error, but MUST NOT panic." A closed pane is read by a renderer that has not
// noticed yet, every single time a session is torn down.
func contractNoPanicAfterClose(t *testing.T, f backendFactory) {
	b := f.new(6, 3)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a method panicked after Close: %v", r)
		}
	}()
	_ = b.Name()
	_, _ = b.Size()
	_, _ = b.Cell(0, 0)
	_, _ = b.Cell(99, 99)
	_ = b.Cursor()
	_ = b.Damage()
	_ = b.AltScreen()
	_, _ = b.Write([]byte("x"))
	_ = b.Resize(7, 3)
	_ = b.SendKey(KeyEvent{Code: "enter", Press: true})
	_ = b.SendMouse(MouseEvent{Button: MouseLeft, Action: MousePress})
	_ = b.Paste([]byte("hi"))
	_, _ = b.Snapshot()
	_ = b.Restore(&Snapshot{Cols: 6, Rows: 3})
}
