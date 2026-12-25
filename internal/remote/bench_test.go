package remote

import (
	"io"
	"log/slog"
	"testing"

	"github.com/Dukotah/hv/internal/benchdata"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// BenchmarkMirrorApply is a remote client applying a Claude Code session's
// output to its mirror of the pane (#74): the sequence check and the emulator
// write, per pane.output event, in 4 KiB chunks. The stream is
// benchdata.Session: synthetic unless HV_BENCH_STREAM names a recording.
//
// The mirror is built by hand rather than through a daemon connection, so the
// benchmark measures mirror.apply and not a socket. It never goes stale, so its
// resync loop is not started.
//
//	go test -run='^$' -bench=MirrorApply -benchmem ./internal/remote
func BenchmarkMirrorApply(b *testing.B) {
	stream, what := benchdata.Session()
	b.Log(what)
	chunks := benchdata.Chunks(stream, 4096)

	m := &Manager{
		opt:     Options{}.withDefaults(),
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		mirrors: map[paneKey]*mirror{},
		subs:    map[session.ID]map[uint64]*sub{},
	}
	mi := &mirror{
		m: m, sess: "s1", pane: "p1",
		vt:       pane.NewVT(120, 40, m.opt.ScrollbackLines),
		wake:     make(chan struct{}, 1),
		anchored: true,
		nextSeq:  1,
	}
	go func() { _, _ = io.Copy(io.Discard, mi.vt.Input()) }()
	b.Cleanup(func() { _ = mi.vt.Close() })

	ev := &daemon.PaneOutputEvent{SessionID: "s1", PaneID: "p1"}
	var seq uint64
	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	for b.Loop() {
		for _, c := range chunks {
			seq++
			ev.Seq, ev.Data = seq, c
			mi.apply(ev)
			mi.vt.Damage() // a frame drains it, as the pane view does
		}
	}
	b.StopTimer()
	mi.mu.Lock()
	defer mi.mu.Unlock()
	if mi.stale || mi.nextSeq != seq+1 {
		b.Fatalf("the mirror did not apply every chunk in order (stale=%v next=%d want %d)", mi.stale, mi.nextSeq, seq+1)
	}
}
