package pane

import (
	"testing"

	"github.com/Dukotah/hv/internal/benchdata"
)

// BenchmarkSearch is copy mode's search over a full scrollback: 10,000 lines of
// a scrolling build log at 120 columns, read the way copy mode reads it (a
// snapshot window), searched for a word that is rare, a word that is on most
// lines (capped as copy mode caps it), and a regular expression.
//
//	go test -run='^$' -bench=Search -benchmem ./internal/pane
func BenchmarkSearch(b *testing.B) {
	const lines = 10000
	v := benchVT(b, 120, 40)
	v.em.SetScrollbackSize(lines)
	feed(v, benchdata.Chunks(benchdata.ScrollBurst(1<<20), 4096))
	snap, err := v.SnapshotWindow(lines)
	if err != nil {
		b.Fatal(err)
	}
	rows := append(append([]Row{}, snap.Scrollback...), snap.Grid...)
	b.Logf("%d rows searched", len(rows))
	for _, tc := range []struct {
		name string
		q    Query
	}{
		{"literal=rare", Query{Pattern: "no such text anywhere"}},
		{"literal=common", Query{Pattern: "e", Max: 10000}},
		{"regex", Query{Pattern: `case_\d+`, Regex: true, Max: 10000}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m, err := NewMatcher(tc.q)
			if err != nil {
				b.Fatal(err)
			}
			var out []Match
			b.ReportAllocs()
			for b.Loop() {
				out = m.Search(rows, snap.Cols, 0, out[:0])
			}
		})
	}
}
