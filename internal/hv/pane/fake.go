package pane

import (
	"errors"
	"io"
	"sync"
)

// Fake is a test double for [PaneBackend]. It is NOT an emulator and MUST NOT
// ship in any code path a user reaches.
//
// It parses no escape sequences at all: Write appends to a byte log, the grid is
// whatever a test calls [Fake.SetCell] with, and Damage reports whatever those
// calls touched. It exists so that 2c (layout) and 2d (input) can be written and
// tested against the interface before 2b's x/vt adapter lands, and so that the
// daemon's snapshot verbs have something to snapshot.
//
// Name returns "fake" precisely so that a snapshot produced in a test is
// identifiable as one.
type Fake struct {
	mu         sync.RWMutex
	cols, rows int
	cells      map[[2]int]Cell
	cursor     Cursor
	damage     []Region
	alt        bool
	title      string

	// Written is every byte handed to Write, in order.
	Written []byte
	// Keys, Mice and Pastes record input, for assertions.
	Keys   []KeyEvent
	Mice   []MouseEvent
	Pastes [][]byte

	// FailResize, FailRestore and FailSnapshot make the corresponding method
	// return an error, so callers' fallback paths are testable.
	FailResize, FailRestore, FailSnapshot bool

	inR    *io.PipeReader
	inW    *io.PipeWriter
	closed bool
}

var _ PaneBackend = (*Fake)(nil)

// ErrFake is returned by a Fake whose Fail* flag is set.
var ErrFake = errors.New("pane: fake backend failure (test-injected)")

// NewFake returns a Fake sized cols x rows.
func NewFake(cols, rows int) *Fake {
	r, w := io.Pipe()
	return &Fake{cols: cols, rows: rows, cells: map[[2]int]Cell{}, inR: r, inW: w}
}

// Name implements [PaneBackend].
func (f *Fake) Name() string { return "fake" }

// Write implements [PaneBackend] by logging bytes. It parses nothing.
func (f *Fake) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Written = append(f.Written, p...)
	return len(p), nil
}

// Resize implements [PaneBackend].
func (f *Fake) Resize(cols, rows int) error {
	if f.FailResize {
		return ErrFake
	}
	if cols < 1 || rows < 1 {
		return errors.New("pane: fake: size must be positive")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cols, f.rows = cols, rows
	f.damage = append(f.damage, Region{Width: cols, Height: rows})
	return nil
}

// Size implements [PaneBackend].
func (f *Fake) Size() (int, int) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.cols, f.rows
}

// SetCell places a cell and marks it damaged. Test-only helper.
func (f *Fake) SetCell(col, row int, c Cell) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if col < 0 || row < 0 || col >= f.cols || row >= f.rows {
		return
	}
	f.cells[[2]int{col, row}] = c
	f.damage = append(f.damage, Region{X: col, Y: row, Width: 1, Height: 1})
}

// Cell implements [PaneBackend].
func (f *Fake) Cell(col, row int) (Cell, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if col < 0 || row < 0 || col >= f.cols || row >= f.rows {
		return Cell{}, false
	}
	return f.cells[[2]int{col, row}], true
}

// SetCursor sets the cursor. Test-only helper.
func (f *Fake) SetCursor(c Cursor) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cursor = c
}

// Cursor implements [PaneBackend].
func (f *Fake) Cursor() Cursor {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.cursor
}

// Damage implements [PaneBackend], draining as the contract requires.
func (f *Fake) Damage() []Region {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.damage
	f.damage = nil
	return d
}

// SetAltScreen sets the alt-screen flag. Test-only helper.
func (f *Fake) SetAltScreen(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.alt = v
}

// AltScreen implements [PaneBackend].
func (f *Fake) AltScreen() bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.alt
}

// Input implements [PaneBackend]. The Fake writes nothing to it on its own; a
// test may write with [Fake.PushInput].
func (f *Fake) Input() io.Reader { return f.inR }

// PushInput makes bytes readable from Input. Test-only helper; it blocks until
// the reader drains, exactly as a real backend's input pipe does.
func (f *Fake) PushInput(p []byte) error {
	_, err := f.inW.Write(p)
	return err
}

// SendKey implements [PaneBackend] by recording the event.
func (f *Fake) SendKey(k KeyEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Keys = append(f.Keys, k)
	return nil
}

// SendMouse implements [PaneBackend] by recording the event.
func (f *Fake) SendMouse(m MouseEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Mice = append(f.Mice, m)
	return nil
}

// Paste implements [PaneBackend] by recording the text verbatim — notably
// without splitting on newlines, which is the behaviour the ADR-001 gate exists
// to protect.
func (f *Fake) Paste(text []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Pastes = append(f.Pastes, append([]byte(nil), text...))
	return nil
}

// SetTitle sets the pane title. Test-only helper.
func (f *Fake) SetTitle(t string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.title = t
}

// Snapshot implements [PaneBackend].
func (f *Fake) Snapshot() (*Snapshot, error) {
	if f.FailSnapshot {
		return nil, ErrFake
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	s := &Snapshot{
		Backend:   f.Name(),
		Cols:      f.cols,
		Rows:      f.rows,
		AltScreen: f.alt,
		Cursor:    f.cursor,
		Title:     f.title,
	}
	for y := 0; y < f.rows; y++ {
		line := make([]Cell, f.cols)
		for x := 0; x < f.cols; x++ {
			line[x] = f.cells[[2]int{x, y}]
		}
		s.Grid = append(s.Grid, RowFromCells(line))
	}
	return s, nil
}

// Restore implements [PaneBackend].
func (f *Fake) Restore(s *Snapshot) error {
	if f.FailRestore {
		return ErrFake
	}
	if s == nil {
		return errors.New("pane: fake: nil snapshot")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cols, f.rows = s.Cols, s.Rows
	f.alt = s.AltScreen
	f.cursor = s.Cursor
	f.title = s.Title
	f.cells = map[[2]int]Cell{}
	for y, row := range s.Grid {
		for x, c := range row.Cells(s.Cols) {
			if c != (Cell{}) {
				f.cells[[2]int{x, y}] = c
			}
		}
	}
	f.damage = []Region{{Width: f.cols, Height: f.rows}}
	return nil
}

// Close implements [PaneBackend]. Idempotent.
func (f *Fake) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	_ = f.inW.Close()
	return nil
}
