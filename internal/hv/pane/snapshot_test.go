package pane

import (
	"bytes"
	"math/rand"
	"reflect"
	"testing"
)

func TestRowFromCellsRoundTrip(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		cells []Cell
		runs  int
	}{
		{"empty", nil, 0},
		{"all blank", make([]Cell, 10), 0},
		{"one run", []Cell{{Content: "a", Width: 1}, {Content: "a", Width: 1}, {Content: "a", Width: 1}}, 1},
		{"alternating", []Cell{{Content: "a", Width: 1}, {Content: "b", Width: 1}, {Content: "a", Width: 1}}, 3},
		{"trailing blanks dropped", append([]Cell{{Content: "x", Width: 1}}, make([]Cell, 20)...), 1},
		{"style breaks a run", []Cell{
			{Content: "a", Width: 1},
			{Content: "a", Width: 1, Style: Style{Attrs: AttrBold}},
		}, 2},
		{"wide cluster plus continuation", []Cell{
			{Content: "世", Width: 2}, {Content: "", Width: 0},
		}, 1}, // the continuation cell is the zero Cell, so it is a trailing blank
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			row := RowFromCells(tc.cells)
			if len(row.Runs) != tc.runs {
				t.Fatalf("runs = %d, want %d (%+v)", len(row.Runs), tc.runs, row.Runs)
			}
			got := row.Cells(len(tc.cells))
			want := tc.cells
			if want == nil {
				want = []Cell{}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("expand mismatch:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestRowCellsIsBoundsSafe(t *testing.T) {
	t.Parallel()
	// A Row can arrive off the wire with nonsense run counts; expansion must
	// still produce exactly cols cells and never panic.
	r := Row{Runs: []Run{{N: -5, Cell: Cell{Content: "x"}}, {N: 1 << 20, Cell: Cell{Content: "y", Width: 1}}}}
	got := r.Cells(4)
	if len(got) != 4 {
		t.Fatalf("len = %d, want 4", len(got))
	}
	for i, c := range got {
		if c.Content != "y" {
			t.Fatalf("cell %d = %q, want \"y\"", i, c.Content)
		}
	}
	if n := len(r.Cells(0)); n != 0 {
		t.Fatalf("Cells(0) = %d cells", n)
	}
	if n := len(r.Cells(-3)); n != 0 {
		t.Fatalf("Cells(-3) = %d cells", n)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	t.Parallel()
	s := &Snapshot{
		Backend:      "x/vt",
		Cols:         80,
		Rows:         24,
		AltScreen:    true,
		Cursor:       Cursor{X: 5, Y: 3, Style: CursorBar, Blinking: true, Pen: Style{Attrs: AttrBold, Fg: RGB(1, 2, 3)}},
		Modes:        Modes{CursorVisible: true, BracketedPaste: true, Extra: map[string]bool{"future-mode": true}},
		ScrollRegion: Region{Y: 2, Width: 80, Height: 20},
		Title:        "claude — overseer-hv",
		Bounds:       ScrollbackBounds{Total: 5000, Offset: 12, Lines: 2},
	}
	for y := 0; y < s.Rows; y++ {
		line := make([]Cell, s.Cols)
		for x := range line {
			line[x] = Cell{Content: "x", Width: 1, Style: Style{Fg: Indexed(uint8(y))}}
		}
		s.Grid = append(s.Grid, RowFromCells(line))
	}
	s.Scrollback = []Row{
		RowFromCells([]Cell{{Content: "o", Width: 1}}),
		RowFromCells([]Cell{{Content: "l", Width: 1}}),
	}

	enc, err := EncodeSnapshot(s)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !bytes.HasPrefix(enc, snapshotMagic[:]) {
		t.Fatal("encoded snapshot lacks magic")
	}
	got, err := DecodeSnapshot(enc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	s.Version = SnapshotVersion
	if !reflect.DeepEqual(got, s) {
		t.Fatalf("round trip lost data:\n got %+v\nwant %+v", got, s)
	}

	// Determinism: the same snapshot must encode identically, because tests and
	// caches compare bytes.
	enc2, err := EncodeSnapshot(s)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if !bytes.Equal(enc, enc2) {
		t.Fatal("encoding is not deterministic")
	}
}

// TestEncodeDecodePropertyGrids is the property-style pass the lane calls for:
// pseudo-random grids over an alphabet that includes the Phase 0 corpus's hard
// cases (truecolor SGR, box-drawing, wide CJK, emoji) must survive a round trip
// exactly.
func TestEncodeDecodePropertyGrids(t *testing.T) {
	t.Parallel()
	alphabet := []struct {
		s string
		w int
	}{
		{"", 0}, {" ", 1}, {"a", 1}, {"Z", 1}, {"│", 1}, {"┌", 1}, {"─", 1},
		{"世", 2}, {"界", 2}, {"😀", 2}, {"👩‍💻", 2}, {"é", 1},
	}
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		cols := 1 + rng.Intn(120)
		rows := 1 + rng.Intn(60)
		s := &Snapshot{
			Backend: "prop",
			Cols:    cols,
			Rows:    rows,
			Cursor:  Cursor{X: rng.Intn(cols), Y: rng.Intn(rows), Style: CursorStyle(rng.Intn(3))},
			Bounds:  ScrollbackBounds{Total: rng.Intn(10000), Offset: rng.Intn(100)},
		}
		want := make([][]Cell, rows)
		for y := 0; y < rows; y++ {
			line := make([]Cell, cols)
			for x := 0; x < cols; x++ {
				a := alphabet[rng.Intn(len(alphabet))]
				var st Style
				switch rng.Intn(4) {
				case 0:
				case 1:
					st = Style{Attrs: Attr(rng.Intn(1 << 7))}
				case 2:
					st = Style{Fg: RGB(uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256))), Bg: Indexed(uint8(rng.Intn(256)))}
				case 3:
					st = Style{Underline: Underline(rng.Intn(6)), UnderlineColor: RGB(9, 9, 9), Attrs: AttrItalic}
				}
				c := Cell{Content: a.s, Width: a.w, Style: st}
				if rng.Intn(20) == 0 {
					c.Link = Link{URL: "https://example.invalid/x", Params: "id=1"}
				}
				line[x] = c
			}
			want[y] = line
			row := RowFromCells(line)
			row.Wrapped = rng.Intn(2) == 0
			s.Grid = append(s.Grid, row)
		}

		enc, err := EncodeSnapshot(s)
		if err != nil {
			t.Fatalf("seed %d: encode: %v", seed, err)
		}
		got, err := DecodeSnapshot(enc)
		if err != nil {
			t.Fatalf("seed %d: decode: %v", seed, err)
		}
		if got.Cols != cols || got.Rows != rows {
			t.Fatalf("seed %d: size %dx%d, want %dx%d", seed, got.Cols, got.Rows, cols, rows)
		}
		if got.Cursor != s.Cursor {
			t.Fatalf("seed %d: cursor %+v, want %+v", seed, got.Cursor, s.Cursor)
		}
		if len(got.Grid) != rows {
			t.Fatalf("seed %d: %d rows decoded, want %d", seed, len(got.Grid), rows)
		}
		for y := range want {
			if got.Grid[y].Wrapped != s.Grid[y].Wrapped {
				t.Fatalf("seed %d row %d: wrapped flag lost", seed, y)
			}
			if gotCells := got.Grid[y].Cells(cols); !reflect.DeepEqual(gotCells, want[y]) {
				t.Fatalf("seed %d row %d: cells differ", seed, y)
			}
		}
	}
}

func TestDecodeSnapshotRejections(t *testing.T) {
	t.Parallel()
	good, err := EncodeSnapshot(&Snapshot{Cols: 2, Rows: 1})
	if err != nil {
		t.Fatal(err)
	}

	newer := append([]byte(nil), good...)
	newer[6] = byte(SnapshotVersion + 1)
	newer[7] = 0

	badCodec := append([]byte(nil), good...)
	badCodec[8] = 0xEE

	corrupt := append([]byte(nil), good...)
	for i := 10; i < len(corrupt); i++ {
		corrupt[i] ^= 0xFF
	}

	tests := []struct {
		name string
		in   []byte
		want error
	}{
		{"nil", nil, ErrNotSnapshot},
		{"short", []byte("HVS"), ErrNotSnapshot},
		{"raw json", []byte(`{"cols":2,"rows":1}`), ErrNotSnapshot},
		{"newer version", newer, ErrSnapshotVersion},
		{"unknown codec", badCodec, ErrSnapshotCodec},
		{"corrupt body", corrupt, ErrSnapshotCorrupt},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := DecodeSnapshot(tc.in)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !errorIs(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func errorIs(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestEncodeNilSnapshot(t *testing.T) {
	t.Parallel()
	if _, err := EncodeSnapshot(nil); err == nil {
		t.Fatal("expected an error for a nil snapshot")
	}
}

// TestEncodeCompressesRepetition guards the size rationale in EncodeSnapshot's
// comment: a blank 200x50 grid must not cost a byte per cell.
func TestEncodeCompressesRepetition(t *testing.T) {
	t.Parallel()
	s := &Snapshot{Cols: 200, Rows: 50}
	for y := 0; y < 50; y++ {
		s.Grid = append(s.Grid, RowFromCells(make([]Cell, 200)))
	}
	enc, err := EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(enc) > 1024 {
		t.Fatalf("blank 200x50 grid encoded to %d bytes; RLE or compression regressed", len(enc))
	}
}
