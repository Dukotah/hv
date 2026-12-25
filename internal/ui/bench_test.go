package ui

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Frame cost of the pane view (#74). Every benchmark here paints through the
// real paneView, screen buffer and layout tree, over real pane.VT backends (the
// emulator a daemon pane and a remote mirror both paint from). Emulator
// throughput on its own is internal/pane's BenchmarkVTWrite.
//
//	go test -run='^$' -bench=Frame -benchmem ./internal/ui

// benchPanes is the pane counts the frame benchmarks run at: one agent, a
// quad, a 3x3, the ten-agent screen #14 was about, and a stress case.
var benchPanes = []int{1, 4, 9, 10, 50}

// benchW and benchH are big enough that fifty panes still fit with borders.
const benchW, benchH = 400, 120

// newBenchManager is newFakeManager with a BALANCED tree: each new pane splits
// the largest pane across its longer side, so fifty panes tile a screen the way
// a user would arrange them rather than as a spiral of slivers. The session
// streams events, so the view subscribes and repaints on output (#14).
func newBenchManager(tb testing.TB, n, cols, rows int) (*fakeManager, map[session.PaneID]*countingBackend) {
	tb.Helper()
	ids := make([]session.PaneID, n)
	for i := range ids {
		ids[i] = session.PaneID(fmt.Sprintf("p%02d", i))
	}
	tr, err := layout.New(ids[0], layout.DefaultConstraints)
	if err != nil {
		tb.Fatalf("layout.New: %v", err)
	}
	outer := pane.Region{Width: cols, Height: rows - 1}
	for _, id := range ids[1:] {
		var target session.PaneID
		var best pane.Region
		for pid, r := range tr.Geometry(outer) {
			a, ba := r.Width*r.Height, best.Width*best.Height
			if a > ba || (a == ba && pid < target) {
				target, best = pid, r
			}
		}
		o := layout.Columns
		if best.Height*2 > best.Width { // a cell is about twice as tall as wide
			o = layout.Rows
		}
		if err := tr.Split(target, o, id); err != nil {
			tb.Fatalf("layout.Split: %v", err)
		}
	}
	_ = tr.SetFocus(ids[0])
	m := &fakeManager{
		id: "s1", name: "bench", tree: tr,
		backends:  map[session.PaneID]pane.PaneBackend{},
		noBackend: map[session.PaneID]bool{},
		events:    make(chan session.Event, 64),
	}
	counts := map[session.PaneID]*countingBackend{}
	g := tr.Geometry(outer)
	for _, id := range ids {
		r := borderInset(g[id])
		v := pane.NewVT(max(r.Width, 1), max(r.Height, 1), 100)
		go func() { _, _ = io.Copy(io.Discard, v.Input()) }()
		tb.Cleanup(func() { _ = v.Close() })
		// A screen of styled text, so a full repaint copies real cells.
		for y := 0; y < r.Height; y++ {
			_, _ = fmt.Fprintf(v, "\x1b[%d;1H\x1b[38;2;215;119;87m⏺\x1b[0m %s line %d of an agent's transcript", y+1, id, y)
		}
		v.Damage()
		c := &countingBackend{PaneBackend: v}
		m.backends[id] = c
		counts[id] = c
		m.panes = append(m.panes, session.PaneInfo{
			ID: id, Cols: r.Width, Rows: r.Height, Title: "pane " + string(id),
			Command: []string{"claude"}, Pid: 1000 + len(m.panes),
		})
	}
	return m, counts
}

// benchView opens a primed, subscribed view and paints until it is settled:
// the first frame is a full repaint and the one after subscribing polls once.
func benchView(b *testing.B, n int) (*fakeManager, *paneView, map[session.PaneID]*countingBackend) {
	b.Helper()
	m, counts := newBenchManager(b, n, benchW, benchH)
	pv := newPaneView(m, "bench")
	pv.open(m.id)
	pv.setSize(benchW, benchH)
	pv.sync(context.Background())
	b.Cleanup(pv.watch.close)
	pv.render()
	pv.render()
	if len(pv.slots) != n || !pv.fits() {
		b.Fatalf("the view laid out %d of %d panes (fits=%v); the benchmark would measure the too-small screen",
			len(pv.slots), n, pv.fits())
	}
	for _, c := range counts {
		c.damage.Store(0)
	}
	pv.scr.resetWrites()
	return m, pv, counts
}

// markOutput tells the view a pane printed, exactly as the watch's pump does on
// an EventPaneOutput, but synchronously, so the frame that follows is certain
// to see it.
func markOutput(pv *paneView, sid session.ID, id session.PaneID) {
	pv.watch.mu.Lock()
	pv.watch.dirty[paneKey{sid, id}] = true
	pv.watch.mu.Unlock()
}

// BenchmarkFrameIdle is a frame with N panes and no output: the floor every
// ten-agent screen pays on every tick. It must not ask any backend for Damage
// or write any cell (#14), and the benchmark fails if it does. The CI gate also
// fails a PR that adds an allocation to it.
func BenchmarkFrameIdle(b *testing.B) {
	for _, n := range benchPanes {
		b.Run(fmt.Sprintf("panes=%d", n), func(b *testing.B) {
			_, pv, counts := benchView(b, n)
			b.ReportAllocs()
			for b.Loop() {
				pv.render()
			}
			b.StopTimer()
			if d := totalDamage(counts); d != 0 {
				b.Fatalf("idle frames made %d Damage calls; an idle frame must make none", d)
			}
			if w := pv.scr.resetWrites(); w != 0 {
				b.Fatalf("idle frames wrote %d cells; want 0", w)
			}
		})
	}
}

// BenchmarkFrameBusy is a frame in which one pane of N printed: its spinner,
// input and status lines were redrawn (three rows, written to its emulator
// inside the loop), and the other N-1 are idle. Only the busy pane may be asked
// for Damage.
func BenchmarkFrameBusy(b *testing.B) {
	for _, n := range benchPanes {
		b.Run(fmt.Sprintf("panes=%d", n), func(b *testing.B) {
			m, pv, counts := benchView(b, n)
			busy := pv.slots[len(pv.slots)/2]
			_, rows := busy.be.Size()
			// Prepared outside the loop, so the frame's allocations are the
			// view's and the emulator's, not fmt's.
			spin := []rune("·✢✳✶✻✽")
			var redraws [16][]byte
			for i := range redraws {
				redraws[i] = []byte(fmt.Sprintf(
					"\x1b[%d;1H\x1b[2K\x1b[38;2;215;119;87m%c\x1b[0m Pondering… (%ds · esc to interrupt)"+
						"\x1b[%d;1H\x1b[2K> typed %d"+
						"\x1b[%d;1H\x1b[2K  ? for shortcuts  ctx %d%%",
					max(rows-2, 1), spin[i%len(spin)], i, max(rows-1, 1), i*7, rows, 40+i))
			}
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				_, _ = busy.be.Write(redraws[i%len(redraws)])
				i++
				markOutput(pv, m.id, busy.id)
				pv.render()
			}
			b.StopTimer()
			for id, c := range counts {
				if id != busy.id && c.damage.Load() != 0 {
					b.Fatalf("idle pane %s was asked for Damage %d times", id, c.damage.Load())
				}
			}
			if counts[busy.id].damage.Load() == 0 {
				b.Fatal("the busy pane was never asked for Damage; the benchmark measured idle frames")
			}
		})
	}
}

// BenchmarkFrameFull is a full repaint of N panes: what a resize, a split, a
// focus change or the first frame costs.
func BenchmarkFrameFull(b *testing.B) {
	for _, n := range benchPanes {
		b.Run(fmt.Sprintf("panes=%d", n), func(b *testing.B) {
			_, pv, _ := benchView(b, n)
			b.ReportAllocs()
			for b.Loop() {
				pv.full = true
				pv.render()
			}
		})
	}
}
