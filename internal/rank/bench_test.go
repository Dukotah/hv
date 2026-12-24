package rank

import (
	"fmt"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// BenchmarkInbox ranks a fleet of N agents in a mix of states, as the Console
// does on every scan (#74). The tracker's stamping runs first, as it does in the
// scan loop.
//
//	go test -run='^$' -bench=Inbox -benchmem ./internal/rank
func BenchmarkInbox(b *testing.B) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	states := []fleet.State{
		fleet.StateWorking, fleet.StateWorking, fleet.StateIdle, fleet.StateNeedsInput,
		fleet.StateDone, fleet.StateLimitReached, fleet.StateUnknown,
	}
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("agents=%d", n), func(b *testing.B) {
			fl := make([]fleet.Session, n)
			for i := range fl {
				fl[i] = fleet.Session{
					ID:          fmt.Sprintf("pid:%d@%d", 1000+i, 1700000000+i),
					Name:        fmt.Sprintf("agent %d", i),
					CWD:         fmt.Sprintf("/home/u/src/project-%d", i%13),
					Kind:        fleet.KindInteractive,
					PID:         1000 + i,
					State:       states[i%len(states)],
					StateReason: "hook: Stop",
					Harness:     "claude-code",
					StartedAt:   now.Add(-time.Duration(i+1) * time.Minute),
				}
				if i%3 != 0 {
					fl[i].LastChange = now.Add(-time.Duration(i%60) * time.Second)
				}
			}
			tr := NewTracker()
			b.ReportAllocs()
			for b.Loop() {
				Inbox(tr.Stamp(fl, now), now)
			}
		})
	}
}
