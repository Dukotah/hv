package daemon

import (
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/Dukotah/hv/internal/benchdata"
	"github.com/Dukotah/hv/internal/session"
)

// BenchmarkBroadcast is the daemon's half of fan-out: a 1 MiB burst of one
// pane's output, in 4 KiB chunks, turned into a pane.output frame for each of 1
// and 8 attached clients and encoded as the writer sends it (#74). Per client
// that is a copy of the chunk, a sequence number, the payload's JSON (base64)
// and the frame's JSON; the socket write itself is io.Discard.
//
//	go test -run='^$' -bench=Broadcast -benchmem ./internal/daemon
func BenchmarkBroadcast(b *testing.B) {
	burst := benchdata.ScrollBurst(1 << 20)
	chunks := benchdata.Chunks(burst, 4096)
	h := &managerHandlers{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, n := range []int{1, 8} {
		b.Run(fmt.Sprintf("clients=%d", n), func(b *testing.B) {
			type client struct {
				a   *attachment
				enc *Encoder
			}
			cs := make([]client, n)
			for i := range cs {
				cs[i] = client{
					a:   &attachment{id: fmt.Sprintf("a%d", i), session: "s1", h: h},
					enc: NewEncoder(io.Discard),
				}
			}
			b.SetBytes(int64(len(burst)))
			b.ReportAllocs()
			for b.Loop() {
				for _, c := range chunks {
					ev := session.Event{Kind: session.EventPaneOutput, Session: "s1", Pane: "p1", Data: c}
					for _, cl := range cs {
						f, _ := cl.a.translate(ev)
						if err := cl.enc.Encode(f); err != nil {
							b.Fatal(err)
						}
					}
				}
			}
		})
	}
}
