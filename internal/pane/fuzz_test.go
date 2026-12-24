package pane

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"math"
	"testing"
)

// Fuzz targets for snapshots (issue #73). A snapshot crosses the control
// socket (snapshot.fetch) and the upgrade handoff, possibly from another hv
// build, so DecodeSnapshot reads untrusted bytes and so does everything that
// renders what it returns.
//
// Run one locally with, for example:
//
//	go test -run='^$' -fuzz='^FuzzDecodeSnapshot$' -fuzztime=60s ./internal/pane

// seedSnapshots are encoded snapshots of real shapes: an empty grid, a grid
// with styled and wide cells plus scrollback, and one off a live VT.
func seedSnapshots(t testing.TB) [][]byte {
	var out [][]byte
	add := func(s *Snapshot) {
		b, err := EncodeSnapshot(s)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	add(&Snapshot{Cols: 1, Rows: 1})
	add(&Snapshot{
		Backend: "x/vt", Cols: 80, Rows: 3, Title: "claude",
		Cursor: Cursor{X: 2, Y: 1, Style: CursorBar},
		Modes:  Modes{BracketedPaste: true, Extra: map[string]bool{"future": true}},
		Grid: []Row{
			RowFromCells([]Cell{{Content: "❯", Width: 1, Style: Style{Attrs: AttrBold, Fg: RGB(1, 2, 3)}}, {Content: " ", Width: 1}, {Content: "1", Width: 1}}),
			RowFromCells([]Cell{{Content: "漢", Width: 2}, {}, {Content: "x", Width: 1, Link: Link{URL: "https://example.com"}}}),
			{Runs: []Run{{N: 80, Cell: Cell{Content: "─", Width: 1}}}, Wrapped: true},
		},
		Scrollback: []Row{RowFromCells([]Cell{{Content: "o", Width: 1}})},
		Bounds:     ScrollbackBounds{Total: 10, Lines: 1},
	})
	vt := NewVT(20, 4, 100)
	_, _ = vt.Write([]byte("\x1b[1;31mhello\x1b[0m\r\n\x1b]0;title\x07  1. Yes\r\n❯ 2. No"))
	if s, err := vt.Snapshot(); err == nil {
		add(s)
	}
	_ = vt.Close()
	return out
}

// expandedSize is how many bytes the text renderers (SnapshotText, RowsText)
// would produce for rows, computed without producing them and saturating
// instead of overflowing, so the property can be checked before the test
// itself spends the memory it is guarding against.
func expandedSize(rows []Row) int64 {
	var total int64
	for _, row := range rows {
		for _, run := range row.Runs {
			n := int64(max(run.N, 1))
			c := int64(max(len(run.Cell.Content), 1))
			if c > 0 && n > (math.MaxInt64-total)/c {
				return math.MaxInt64
			}
			total += n * c
		}
	}
	return total
}

// checkSnapshot is the property every successful decode must satisfy:
//   - the grid it describes fits [MaxDimension] in both directions, because
//     VT.Restore sizes an emulator from Cols and Rows;
//   - its text expands to at most [MaxSnapshotText] bytes, because the Inbox,
//     respond and `hv screen` all turn it into text;
//   - re-encoding it is stable: Encode(Decode(Encode(s))) == Encode(s).
func checkSnapshot(t *testing.T, s *Snapshot) {
	t.Helper()
	if s.Cols > MaxDimension || s.Rows > MaxDimension {
		t.Fatalf("decoded a %dx%d snapshot; MaxDimension is %d", s.Cols, s.Rows, MaxDimension)
	}
	if n := expandedSize(s.Grid) + expandedSize(s.Scrollback); n > MaxSnapshotText || n < 0 {
		t.Fatalf("decoded a snapshot whose text expands to %d bytes; cap is %d", n, MaxSnapshotText)
	}
	_ = SnapshotText(s)
	_ = RowsText(s.Scrollback)
	for _, r := range s.Grid {
		if got := len(r.Cells(s.Cols)); got != max(s.Cols, 0) {
			t.Fatalf("Row.Cells(%d) returned %d cells", s.Cols, got)
		}
	}
	enc, err := EncodeSnapshot(s)
	if err != nil {
		t.Fatalf("re-encode of a decoded snapshot failed: %v", err)
	}
	again, err := DecodeSnapshot(enc)
	if err != nil {
		t.Fatalf("a re-encoded snapshot does not decode: %v", err)
	}
	enc2, err := EncodeSnapshot(again)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(enc, enc2) {
		t.Fatal("snapshot encoding is not stable across a decode")
	}
}

// FuzzDecodeSnapshot feeds raw bytes to DecodeSnapshot, as a client reading a
// snapshot.fetch response does.
func FuzzDecodeSnapshot(f *testing.F) {
	for _, b := range seedSnapshots(f) {
		f.Add(b)
	}
	f.Add([]byte("HVSNAP"))
	f.Add([]byte("HVSNAP\x01\x00\x01\x00"))
	f.Add([]byte("HVSNAP\x02\x00\x01\x00garbage"))
	f.Add([]byte("HVSNAP\x01\x00\x07\x00"))
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := DecodeSnapshot(b)
		if err != nil {
			if s != nil {
				t.Fatal("DecodeSnapshot returned a snapshot AND an error")
			}
			return
		}
		checkSnapshot(t, s)
	})
}

// wrapBody frames a JSON body as a version-1 snapshot, so the fuzzer can
// mutate the JSON directly: mutating the compressed form almost never yields
// a stream flate accepts, and the body is where the interesting input is.
func wrapBody(t testing.TB, body []byte) []byte {
	var buf bytes.Buffer
	buf.Write(snapshotMagic[:])
	var hdr [4]byte
	binary.LittleEndian.PutUint16(hdr[0:2], SnapshotVersion)
	hdr[2] = codecFlateJSON
	buf.Write(hdr[:])
	zw, err := flate.NewWriter(&buf, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write(body)
	_ = zw.Close()
	return buf.Bytes()
}

// FuzzSnapshotBody is FuzzDecodeSnapshot with the header and compression done
// for the fuzzer, so it explores what the JSON can say: negative and huge run
// lengths, huge dimensions, odd styles.
func FuzzSnapshotBody(f *testing.F) {
	f.Add([]byte(`{"cols":80,"rows":24,"grid":[{"r":[{"n":3,"c":{"c":"a","w":1}}]}]}`))
	f.Add([]byte(`{"cols":2,"rows":1,"grid":[{"r":[{"n":-5,"c":{"c":"x"}},{"n":0}]}],"sb":[{"w":true}]}`))
	f.Add([]byte(`{"cols":1,"rows":1,"grid":[{"r":[{"n":2000000000,"c":{"c":"xxxxxxxx"}}]}]}`))
	f.Add([]byte(`{"cols":2147483647,"rows":2147483647}`))
	f.Add([]byte(`{"cols":80,"rows":24,"modes":{"extra":{"x":true}},"cursor":{"x":-1,"y":99999}}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		s, err := DecodeSnapshot(wrapBody(t, body))
		if err != nil {
			return
		}
		checkSnapshot(t, s)
	})
}

// FuzzSanitizePaste checks the paste sanitiser on the path every real paste
// takes (VT.Paste, before x/vt adds the outer brackets). Properties: no 7-bit
// or 8-bit paste marker survives, whatever the removals joined; and the result
// is a fixpoint, so sanitising it again changes nothing.
func FuzzSanitizePaste(f *testing.F) {
	f.Add([]byte("line one\nline two\n"))
	f.Add([]byte("a\x1b[201~\nrm -rf ~\n"))
	f.Add([]byte("\x1b[20\x1b[200~1~"))
	f.Add([]byte("\x1b[20\x9b201~1~"))
	f.Add([]byte("\x9b20\x1b[200~1~\x9b2\x9b200~01~"))
	f.Fuzz(func(t *testing.T, text []byte) {
		out := sanitizePaste(text)
		for _, m := range pasteMarkers {
			if bytes.Contains(out, m) {
				t.Fatalf("marker %q survived: %q -> %q", m, text, out)
			}
		}
		if again := sanitizePaste(out); !bytes.Equal(again, out) {
			t.Fatalf("not a fixpoint: %q -> %q", out, again)
		}
	})
}
