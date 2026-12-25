package pane

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// SnapshotVersion is the version this build writes. Bump it when the meaning of
// an existing field changes; adding a new optional field does NOT need a bump,
// because decoding ignores unknown fields.
const SnapshotVersion uint16 = 1

// snapshotMagic prefixes every encoded snapshot so a truncated file, a protocol
// payload read at the wrong offset, or a raw JSON blob is rejected immediately
// instead of decoding into a plausible-looking empty grid.
var snapshotMagic = [6]byte{'H', 'V', 'S', 'N', 'A', 'P'}

// Snapshot codecs. The codec byte is separate from the version so a future
// encoding (say CBOR, or raw columnar cells) can be introduced without
// invalidating readers of version 1.
const (
	codecFlateJSON uint8 = 1
)

// Snapshot errors. Every one of these is survivable: the caller's fallback is a
// clean repaint from the PTY, per ADR-001 §Consequences. None of them may be
// treated as a reason to kill a pane.
var (
	// ErrNotSnapshot means the bytes are not an hv snapshot at all.
	ErrNotSnapshot = errors.New("pane: not an hv snapshot")
	// ErrSnapshotVersion means the snapshot is newer than this build understands.
	ErrSnapshotVersion = errors.New("pane: snapshot version is newer than this build")
	// ErrSnapshotCodec means the body encoding is unknown.
	ErrSnapshotCodec = errors.New("pane: unknown snapshot codec")
	// ErrSnapshotCorrupt means the header was fine and the body was not.
	ErrSnapshotCorrupt = errors.New("pane: snapshot body is corrupt")
)

// MaxSnapshotBody caps how much decompressed JSON a snapshot may expand to.
//
// A snapshot arrives over the control socket (daemon.SnapshotFetchResponse) and
// may be written by another build, so the compressed bytes are untrusted input.
// DEFLATE expands pathologically — a few kilobytes of zeros inflate to
// gigabytes — so a bounded read is the difference between a rejected snapshot
// and an OOM-killed daemon holding the user's live agent panes. 64 MiB is far
// above any real grid plus its scrollback window: a 500x200 grid with 10k
// scrollback lines is single-digit megabytes of this JSON.
const MaxSnapshotBody = 64 << 20

// MaxDimension caps a pane's width and height in cells, wherever a size
// arrives from outside the process: a snapshot's Cols and Rows, and a
// client's viewport in a daemon request. A terminal emulator allocates its
// grid from these two numbers, so without a cap one frame naming a
// 2147483647-column pane is an out-of-memory kill of the daemon that holds
// every live agent. 2048 is several times the widest real terminal (an 8K
// display at a 5-pixel font is about 1500 columns) and keeps the largest grid
// at four million cells.
const MaxDimension = 2048

// MaxSnapshotText caps how much text a snapshot's rows may expand to.
//
// A row is run-length encoded, so a few bytes of JSON ({"n":2000000000,...})
// describe two billion cells, and SnapshotText and RowsText — which every
// screen reader in hv calls on a decoded snapshot — would build them all.
// The cap is on the expansion rather than on any one run, because many runs
// of moderate length add up the same way. 128 MiB is far above a real one: a
// 2048-column grid with 10k lines of scrollback at four bytes a cell is 80 MiB,
// and a typical agent pane is under one.
const MaxSnapshotText = 128 << 20

// Run is a horizontal run of identical cells.
//
// Terminal rows are overwhelmingly repetitive — a blank row is one run, and an
// agent TUI's box-drawing rows are a handful — so run-length encoding a row
// before serialising is the single biggest size win available, and it costs one
// comparison per cell to produce.
type Run struct {
	N    int  `json:"n"`
	Cell Cell `json:"c,omitempty"`
}

// Row is one grid line.
//
// Wrapped records that this line continued onto the next one rather than ending
// there. It is advisory: a backend with no wrap tracking leaves it false, and a
// reader uses it only to rejoin lines for copy/search (Phase 5), never to decide
// what to paint.
type Row struct {
	Runs    []Run `json:"r,omitempty"`
	Wrapped bool  `json:"w,omitempty"`
}

// Modes are the terminal mode flags that survive a detach.
//
// Only modes that change how hv itself behaves are named. Everything else the
// program set is the backend's business and is not carried, because hv would
// only be able to replay it wrongly.
//
// Extra exists for forward compatibility in the other direction: a newer hv may
// record a mode this build has never heard of, and this build must preserve it
// across a decode/encode round-trip rather than silently drop it.
type Modes struct {
	CursorVisible         bool            `json:"cursor,omitempty"`
	BracketedPaste        bool            `json:"bpaste,omitempty"`
	MouseReporting        bool            `json:"mouse,omitempty"`
	FocusEvents           bool            `json:"focus,omitempty"`
	ApplicationCursorKeys bool            `json:"appcursor,omitempty"`
	ApplicationKeypad     bool            `json:"appkeypad,omitempty"`
	AutoWrap              bool            `json:"wrap,omitempty"`
	OriginMode            bool            `json:"origin,omitempty"`
	ReverseVideo          bool            `json:"reverse,omitempty"`
	Extra                 map[string]bool `json:"extra,omitempty"`
}

// ScrollbackBounds describes the scrollback *window* carried by a snapshot.
//
// A snapshot does not carry all scrollback: an agent session's ring can be tens
// of thousands of lines, and reattach only needs what the user can see plus
// enough to scroll a little without a visible gap. Total is how many lines the
// live ring held, Offset is how far the viewport was scrolled back from the
// bottom (0 = at the bottom), and Lines is how many trailing ring lines
// [Snapshot].Scrollback actually contains.
type ScrollbackBounds struct {
	Total  int `json:"total,omitempty"`
	Offset int `json:"offset,omitempty"`
	Lines  int `json:"lines,omitempty"`
}

// Snapshot is the state needed to repaint a pane on reattach.
//
// It is NOT a session transcript and NOT a replay log. The acceptance test is
// narrow and byte-exact: Restore(Snapshot()) must produce an identical rendered
// grid, cursor position and scrollback offset for the Phase 0 corpus.
type Snapshot struct {
	// Version is set by [EncodeSnapshot]; a hand-built Snapshot may leave it 0.
	Version uint16 `json:"v,omitempty"`
	// Backend is the producing [PaneBackend.Name], for diagnosis only. A reader
	// MUST NOT refuse a snapshot because another backend wrote it: that is the
	// whole point of owning the format rather than using libghostty's.
	Backend string `json:"backend,omitempty"`

	Cols int `json:"cols"`
	Rows int `json:"rows"`

	// AltScreen records which screen the grid came from. A snapshot taken on the
	// alt screen carries the alt grid and an empty Scrollback, because
	// alt-screen frames never enter scrollback.
	AltScreen bool `json:"alt,omitempty"`

	Cursor Cursor `json:"cursor,omitempty"`
	Modes  Modes  `json:"modes,omitempty"`

	// ScrollRegion is the DECSTBM margin region, in cell coordinates. A zero
	// Region means "the whole screen".
	ScrollRegion Region `json:"region,omitempty"`

	// Grid is exactly Rows rows of at most Cols columns' worth of runs.
	Grid []Row `json:"grid,omitempty"`
	// Scrollback is the trailing window of ring lines, oldest first.
	Scrollback []Row `json:"sb,omitempty"`
	// Bounds describes what Scrollback is a window onto.
	Bounds ScrollbackBounds `json:"bounds,omitempty"`

	// Title is the pane title the program set (OSC 0/2), carried so a reattached
	// client's tab bar is right before the program repaints.
	Title string `json:"title,omitempty"`
}

// RowFromCells run-length encodes one row. Trailing blank cells are dropped:
// they are the single most common content in a terminal grid, and a reader
// expands a short row back to full width with zero cells.
func RowFromCells(cells []Cell) Row {
	end := len(cells)
	for end > 0 && cells[end-1] == (Cell{}) {
		end--
	}
	if end == 0 {
		return Row{}
	}
	var runs []Run
	for i := 0; i < end; {
		j := i + 1
		for j < end && cells[j] == cells[i] {
			j++
		}
		runs = append(runs, Run{N: j - i, Cell: cells[i]})
		i = j
	}
	return Row{Runs: runs}
}

// Cells expands a row to exactly cols cells, padding with blanks and truncating
// anything a resize left over-long. A run with N <= 0 is skipped rather than
// trusted, because a Row can arrive off the wire.
func (r Row) Cells(cols int) []Cell {
	if cols < 0 {
		cols = 0
	}
	out := make([]Cell, cols)
	i := 0
	for _, run := range r.Runs {
		for n := 0; n < run.N && i < cols; n++ {
			out[i] = run.Cell
			i++
		}
		if i >= cols {
			break
		}
	}
	return out
}

// Width returns how many cells the row's runs describe.
func (r Row) Width() int {
	w := 0
	for _, run := range r.Runs {
		if run.N > 0 {
			w += run.N
		}
	}
	return w
}

// EncodeSnapshot serialises s.
//
// Encoding: a 10-byte self-describing header (magic, version, codec) followed by
// DEFLATE-compressed JSON of the run-length-encoded grid.
//
// Why this and not something tighter:
//
//   - Forward compatibility is the binding constraint. A snapshot is written by
//     one hv build and read by another after an upgrade, mid-session, with a
//     live agent on the other end. JSON gives "unknown field is ignored, missing
//     field is a zero value" for free, which is exactly the churn-tolerance the
//     roadmap's risk table asks for. A hand-rolled binary layout gives none of
//     that without a schema, and a schema is a dependency we are not allowed.
//   - Size is handled by the two cheap transforms rather than by the codec: RLE
//     per row, plus dropping trailing blanks, plus flate over the result. A
//     typical 200x50 idle agent grid encodes to a few kilobytes; the JSON keys
//     are short on purpose and flate dedupes the repetition that remains.
//   - Speed is not the constraint. A snapshot is taken on detach and on request,
//     not per frame — per-frame updates are damage-driven and never touch this
//     path — so a millisecond of flate is free, while a per-frame format would
//     have ruled JSON out.
//
// If snapshots ever do land on a hot path, the codec byte is the escape hatch:
// add a codec, keep version 1, and old readers still reject cleanly.
func EncodeSnapshot(s *Snapshot) ([]byte, error) {
	if s == nil {
		return nil, errors.New("pane: nil snapshot")
	}
	cp := *s
	cp.Version = SnapshotVersion
	body, err := json.Marshal(&cp)
	if err != nil {
		return nil, fmt.Errorf("pane: marshal snapshot: %w", err)
	}
	var buf bytes.Buffer
	buf.Write(snapshotMagic[:])
	var hdr [4]byte
	binary.LittleEndian.PutUint16(hdr[0:2], SnapshotVersion)
	hdr[2] = codecFlateJSON
	hdr[3] = 0 // reserved; readers MUST ignore it
	buf.Write(hdr[:])
	zw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		return nil, fmt.Errorf("pane: flate writer: %w", err)
	}
	if _, err := zw.Write(body); err != nil {
		return nil, fmt.Errorf("pane: compress snapshot: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("pane: compress snapshot: %w", err)
	}
	return buf.Bytes(), nil
}

// DecodeSnapshot parses bytes produced by [EncodeSnapshot].
//
// Every failure mode is a named error and none of them is fatal to a pane: the
// caller repaints from the PTY instead. In particular a snapshot written by a
// NEWER hv returns [ErrSnapshotVersion] rather than a partial decode, because a
// half-understood grid on screen is worse than a clean repaint.
func DecodeSnapshot(b []byte) (*Snapshot, error) {
	const headerLen = 10
	if len(b) < headerLen || !bytes.Equal(b[:6], snapshotMagic[:]) {
		return nil, ErrNotSnapshot
	}
	ver := binary.LittleEndian.Uint16(b[6:8])
	if ver > SnapshotVersion {
		return nil, fmt.Errorf("%w: got %d, understand %d", ErrSnapshotVersion, ver, SnapshotVersion)
	}
	switch b[8] {
	case codecFlateJSON:
	default:
		return nil, fmt.Errorf("%w: %d", ErrSnapshotCodec, b[8])
	}
	zr := flate.NewReader(bytes.NewReader(b[headerLen:]))
	defer zr.Close()
	// One byte over the cap is read deliberately, so an oversized body is told
	// apart from one that merely ends exactly at the limit.
	body, err := io.ReadAll(io.LimitReader(zr, MaxSnapshotBody+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSnapshotCorrupt, err)
	}
	if len(body) > MaxSnapshotBody {
		return nil, fmt.Errorf("%w: body exceeds %d bytes decompressed", ErrSnapshotCorrupt, MaxSnapshotBody)
	}
	var s Snapshot
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSnapshotCorrupt, err)
	}
	if s.Cols > MaxDimension || s.Rows > MaxDimension {
		return nil, fmt.Errorf("%w: %dx%d grid exceeds %d cells a side", ErrSnapshotCorrupt, s.Cols, s.Rows, MaxDimension)
	}
	if n := textSize(s.Grid, MaxSnapshotText) + textSize(s.Scrollback, MaxSnapshotText); n > MaxSnapshotText {
		return nil, fmt.Errorf("%w: rows expand past %d bytes of text", ErrSnapshotCorrupt, MaxSnapshotText)
	}
	s.Version = ver
	return &s, nil
}

// textSize is how many bytes [RowsText] would build for rows, counted the way
// RowsText counts (a run shorter than one cell is one cell, an empty cell is a
// space) and stopping once it passes limit, so the count itself never
// overflows.
func textSize(rows []Row, limit int64) int64 {
	var total int64
	for _, row := range rows {
		for _, run := range row.Runs {
			n := int64(max(run.N, 1))
			c := int64(max(len(run.Cell.Content), 1))
			if n > (limit-total)/c {
				return limit + 1
			}
			total += n * c
		}
	}
	return total
}
