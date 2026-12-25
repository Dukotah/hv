package record

import (
	"io"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/benchdata"
	"github.com/Dukotah/hv/internal/session"
)

// BenchmarkRecord is a 1 MiB burst of output, in the 4 KiB chunks a PTY read
// hands on, going through a recorder (#75). stage=enqueue is what the
// recorder's reading side pays per chunk to take it off its subscription
// (copy, timestamp, non-blocking queue) — the only part on the fan-out's
// side of the queue, and the part that must stay small. stage=encode is the
// writing side: asciicast encoding into a buffered file, here io.Discard.
//
//	go test -run='^$' -bench=Record -benchmem ./internal/record
func BenchmarkRecord(b *testing.B) {
	burst := benchdata.ScrollBurst(1 << 20)
	chunks := benchdata.Chunks(burst, 4096)

	b.Run("stage=enqueue", func(b *testing.B) {
		cw, _ := NewWriter(io.Discard, Header{Width: 80, Height: 24}, 0)
		r := newRecorder("s1", "p1", cw, nopCloser{}, time.Now(), time.Now, nil, 80, 24,
			Options{Queue: len(chunks) + 1, QueueBytes: 2 << 20})
		b.SetBytes(int64(len(burst)))
		b.ReportAllocs()
		for b.Loop() {
			for _, c := range chunks {
				r.offer(item{kind: itemOutput, at: r.now(), data: append([]byte(nil), c...)})
			}
			for len(r.q) > 0 {
				it := <-r.q
				r.queued.Add(-int64(len(it.data)))
			}
		}
	})

	b.Run("stage=encode", func(b *testing.B) {
		cw, _ := NewWriter(io.Discard, Header{Width: 80, Height: 24}, 0)
		b.SetBytes(int64(len(burst)))
		b.ReportAllocs()
		var t time.Duration
		for b.Loop() {
			for _, c := range chunks {
				t += time.Millisecond
				_ = cw.Output(t, c)
			}
			_ = cw.Flush()
		}
	})

	b.Run("stage=all", func(b *testing.B) {
		b.SetBytes(int64(len(burst)))
		b.ReportAllocs()
		for b.Loop() {
			cw, _ := NewWriter(io.Discard, Header{Width: 80, Height: 24}, 0)
			r := newRecorder("s1", "p1", cw, nopCloser{}, time.Now(), time.Now, nil, 80, 24, Options{})
			ch := make(chan session.Event, session.DefaultSubscriberBuffer)
			go r.read(ch)
			go r.write()
			for _, c := range chunks {
				ch <- session.Event{Kind: session.EventPaneOutput, Pane: "p1", Data: c}
			}
			close(ch)
			<-r.Done()
		}
	})
}
