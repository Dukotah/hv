package session

import (
	"fmt"
	"testing"

	"github.com/Dukotah/hv/internal/benchdata"
)

// BenchmarkFanout is a pane's output pump publishing a 1 MiB burst, in the
// 4 KiB chunks a PTY read hands on, to 1 and 8 subscribers (#74): the daemon's
// own attachments plus in-process clients. Each subscriber drains its channel on
// its own goroutine, as a client does. The measured cost is what the pump pays,
// which must stay small and must never wait on a subscriber (invariant 9).
//
//	go test -run='^$' -bench=Fanout -benchmem ./internal/session
func BenchmarkFanout(b *testing.B) {
	burst := benchdata.ScrollBurst(1 << 20)
	chunks := benchdata.Chunks(burst, 4096)
	for _, n := range []int{1, 8} {
		b.Run(fmt.Sprintf("subs=%d", n), func(b *testing.B) {
			s := &sess{id: "s1", subs: map[uint64]*sub{}}
			for i := 0; i < n; i++ {
				sb := &sub{ch: make(chan Event, DefaultSubscriberBuffer), stop: make(chan struct{})}
				s.subs[uint64(i)] = sb
				go func() {
					for range sb.ch {
					}
				}()
			}
			b.Cleanup(func() {
				s.mu.Lock()
				for _, sb := range s.subs {
					sb.close()
				}
				s.mu.Unlock()
			})
			b.SetBytes(int64(len(burst)))
			b.ReportAllocs()
			for b.Loop() {
				for _, c := range chunks {
					// paneState.publish, minus the gap bookkeeping.
					s.mu.Lock()
					s.publishLocked(Event{Kind: EventPaneOutput, Session: s.id, Pane: "p1", Data: c})
					s.mu.Unlock()
				}
			}
		})
	}
}
