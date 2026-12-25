package pane

import (
	"io"
	"testing"

	"github.com/Dukotah/hv/internal/benchdata"
)

// Emulator throughput: the cost of feeding a pane's output to its x/vt grid,
// which the daemon pays for every byte every agent prints, and a remote client
// pays again for every pane it mirrors. Run with:
//
//	go test -run='^$' -bench=VT -benchmem ./internal/pane

// benchVT returns a VT whose input pipe is drained, as a real pane's is. x/vt
// answers device queries by writing into that pipe, and an undrained pipe would
// block Write on the first query in a recording.
func benchVT(b *testing.B, cols, rows int) *VT {
	b.Helper()
	v := NewVT(cols, rows, 1000)
	go func() { _, _ = io.Copy(io.Discard, v.Input()) }()
	b.Cleanup(func() { _ = v.Close() })
	return v
}

// feed writes stream to v in PTY-sized chunks and drains the damage after each
// one, as the daemon's pump and a frame would.
func feed(v *VT, chunks [][]byte) {
	for _, c := range chunks {
		_, _ = v.Write(c)
		v.Damage()
	}
}

func benchmarkFeed(b *testing.B, stream []byte, cols, rows int) {
	v := benchVT(b, cols, rows)
	chunks := benchdata.Chunks(stream, 4096)
	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	for b.Loop() {
		feed(v, chunks)
	}
}

// BenchmarkVTWrite is MB/s through the emulator for the three shapes of output
// hv carries: an agent's TUI redrawing its live region, a log scrolling as
// fast as it prints, and a full-screen program repainting the alternate screen.
func BenchmarkVTWrite(b *testing.B) {
	b.Run("stream=claude", func(b *testing.B) {
		s, what := benchdata.Session()
		b.Log(what)
		benchmarkFeed(b, s, 120, 40)
	})
	b.Run("stream=scroll", func(b *testing.B) {
		benchmarkFeed(b, benchdata.ScrollBurst(1<<20), 120, 40)
	})
	b.Run("stream=altscreen", func(b *testing.B) {
		benchmarkFeed(b, benchdata.AltScreenRedraws(120, 40, 60), 120, 40)
	})
}

// BenchmarkVTDamageIdle is what a frame costs a pane that printed nothing: one
// Damage call. The pane view no longer makes it for a pane with no output
// event (#14), but the daemon-side Mux and older clients still do.
func BenchmarkVTDamageIdle(b *testing.B) {
	v := benchVT(b, 120, 40)
	v.Damage()
	b.ReportAllocs()
	for b.Loop() {
		v.Damage()
	}
}

// BenchmarkVTPaste is the backend half of a paste: the marker strip and the
// emulator's bracketed-paste write, for a 64 KiB multi-line payload.
func BenchmarkVTPaste(b *testing.B) {
	v := benchVT(b, 120, 40)
	_, _ = v.Write([]byte("\x1b[?2004h"))
	text := benchdata.ScrollBurst(64 << 10)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	for b.Loop() {
		if err := v.Paste(text); err != nil {
			b.Fatal(err)
		}
	}
}
