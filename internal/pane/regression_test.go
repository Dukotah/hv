package pane

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"testing"
)

// TestDecodeSnapshotRefusesADecompressionBomb pins the bound on decompressed
// snapshot bodies.
//
// A snapshot is untrusted input: it crosses the control socket as
// daemon.SnapshotFetchResponse.Encoded and may have been written by another
// build. DEFLATE expands pathologically, so an unbounded io.ReadAll here let a
// few hundred kilobytes on the wire inflate into gigabytes of resident memory
// inside the daemon that owns the user's live agent panes. The bomb must come
// back as ErrSnapshotCorrupt — a survivable error whose caller repaints from
// the PTY — and never as an allocation.
func TestDecodeSnapshotRefusesADecompressionBomb(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(snapshotMagic[:])
	var hdr [4]byte
	binary.LittleEndian.PutUint16(hdr[0:2], SnapshotVersion)
	hdr[2] = codecFlateJSON
	buf.Write(hdr[:])

	zw, err := flate.NewWriter(&buf, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	// 256 MiB of zeros: four times the cap, and a couple of hundred KiB on the
	// wire once flate has had it.
	chunk := make([]byte, 1<<20)
	for i := 0; i < 256; i++ {
		if _, err := zw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if buf.Len() > MaxSnapshotBody {
		t.Fatalf("the bomb is %d compressed bytes, which is not a bomb", buf.Len())
	}

	got, err := DecodeSnapshot(buf.Bytes())
	if !errors.Is(err, ErrSnapshotCorrupt) {
		t.Fatalf("DecodeSnapshot(bomb) = %v, want ErrSnapshotCorrupt", err)
	}
	if got != nil {
		t.Fatal("a rejected snapshot must not come back half-decoded")
	}
}

// TestDecodeSnapshotAcceptsABodyUnderTheCap guards the other side of the bound:
// the cap must not reject an ordinary large grid.
func TestDecodeSnapshotAcceptsABodyUnderTheCap(t *testing.T) {
	s := &Snapshot{Cols: 400, Rows: 200}
	for y := 0; y < 200; y++ {
		cells := make([]Cell, 400)
		for x := range cells {
			cells[x] = Cell{Content: "世", Width: 2, Style: Style{Fg: RGB(uint8(x), uint8(y), 7)}}
		}
		s.Grid = append(s.Grid, RowFromCells(cells))
	}
	enc, err := EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSnapshot(enc)
	if err != nil {
		t.Fatalf("a real 400x200 grid was rejected: %v", err)
	}
	if len(got.Grid) != 200 {
		t.Fatalf("rows = %d", len(got.Grid))
	}
}
