package layout

import (
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

// The property suite uses math/rand with FIXED seeds. A failure here is
// reproducible from the seed printed in the failure message and from nothing
// else, which is the whole reason layout does no I/O.

// randomTree grows a tree by repeatedly splitting a random existing leaf with a
// random orientation and a random ratio. It returns the tree and the leaf ids.
func randomTree(rng *rand.Rand, leaves int, c Constraints) (*Tree, []ID) {
	tr, err := New("p0", c)
	if err != nil {
		panic(err)
	}
	ids := []ID{"p0"}
	for i := 1; i < leaves; i++ {
		target := ids[rng.Intn(len(ids))]
		o := Columns
		if rng.Intn(2) == 1 {
			o = Rows
		}
		id := ID(fmt.Sprintf("p%d", i))
		if err := tr.SplitRatio(target, o, id, rng.Intn(2) == 1, rng.Float64()); err != nil {
			panic(err)
		}
		ids = append(ids, id)
	}
	return tr, ids
}

func randomConstraints(rng *rand.Rand) Constraints {
	return Constraints{
		MinWidth:  1 + rng.Intn(12),
		MinHeight: 1 + rng.Intn(4),
		Gap:       rng.Intn(2),
	}
}

// checkExact is the one property that catches most layout bugs: for any tree
// and any container, the leaves tile the container with no gaps, no overlaps
// and no escapes. It is asserted structurally (every split's children plus its
// divider exactly fill it) and, when there are no dividers, by painting every
// cell and insisting each is covered exactly once.
func checkExact(t *testing.T, tr *Tree, outer pane.Region, what string) {
	t.Helper()
	all := tr.Nodes(outer)
	gap := tr.c.Gap

	var walk func(n *node)
	walk = func(n *node) {
		r := all[n.id]
		if r.Width < 0 || r.Height < 0 {
			t.Fatalf("%s: node %q has a negative dimension %v", what, n.id, r)
		}
		if r.X < outer.X || r.Y < outer.Y ||
			r.X+r.Width > outer.X+outer.Width || r.Y+r.Height > outer.Y+outer.Height {
			t.Fatalf("%s: node %q escapes %v: %v", what, n.id, outer, r)
		}
		if n.isLeaf() {
			return
		}
		ra, rb := all[n.a.id], all[n.b.id]
		if n.orient == Columns {
			used := minInt(gap, r.Width)
			if ra.Width+used+rb.Width != r.Width || ra.X != r.X || rb.X != r.X+ra.Width+used {
				t.Fatalf("%s: split %q does not tile %v exactly: %v %v (gap %d)", what, n.id, r, ra, rb, used)
			}
			if ra.Height != r.Height || rb.Height != r.Height || ra.Y != r.Y || rb.Y != r.Y {
				t.Fatalf("%s: split %q columns do not span %v: %v %v", what, n.id, r, ra, rb)
			}
		} else {
			used := minInt(gap, r.Height)
			if ra.Height+used+rb.Height != r.Height || ra.Y != r.Y || rb.Y != r.Y+ra.Height+used {
				t.Fatalf("%s: split %q does not tile %v exactly: %v %v (gap %d)", what, n.id, r, ra, rb, used)
			}
			if ra.Width != r.Width || rb.Width != r.Width || ra.X != r.X || rb.X != r.X {
				t.Fatalf("%s: split %q rows do not span %v: %v %v", what, n.id, r, ra, rb)
			}
		}
		walk(n.a)
		walk(n.b)
	}
	if tr.root != nil {
		walk(tr.root)
	}

	// Minimums are honoured whenever the container can honour them.
	if tr.Fits(outer) {
		for _, id := range tr.Leaves() {
			r := all[id]
			if r.Width < tr.c.MinWidth || r.Height < tr.c.MinHeight {
				t.Fatalf("%s: leaf %q is %dx%d, below the minimum %dx%d in a container that fits",
					what, id, r.Width, r.Height, tr.c.MinWidth, tr.c.MinHeight)
			}
		}
	}

	if gap != 0 || tr.root == nil {
		// An empty tree covers nothing; with dividers the structural check
		// above is the exact one, since divider cells belong to no leaf.
		return
	}
	// Total cover, the dumb way.
	area := 0
	grid := map[[2]int]ID{}
	for _, id := range tr.Leaves() {
		r := all[id]
		area += r.Width * r.Height
		for y := r.Y; y < r.Y+r.Height; y++ {
			for x := r.X; x < r.X+r.Width; x++ {
				if prev, dup := grid[[2]int{x, y}]; dup {
					t.Fatalf("%s: cell (%d,%d) is in both %q and %q", what, x, y, prev, id)
				}
				grid[[2]int{x, y}] = id
			}
		}
	}
	if want := outer.Width * outer.Height; area != want {
		t.Fatalf("%s: leaf areas sum to %d, container %v is %d", what, area, outer, want)
	}
	if len(grid) != outer.Width*outer.Height {
		t.Fatalf("%s: %d cells covered, container %v has %d", what, len(grid), outer, outer.Width*outer.Height)
	}
}

func TestPropertyRandomTreesTileExactly(t *testing.T) {
	for seed := int64(1); seed <= 60; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			c := randomConstraints(rng)
			tr, _ := randomTree(rng, 1+rng.Intn(24), c)
			for i := 0; i < 8; i++ {
				outer := rect(rng.Intn(5), rng.Intn(5), rng.Intn(200), rng.Intn(60))
				checkExact(t, tr, outer, fmt.Sprintf("seed %d outer %v constraints %+v", seed, outer, c))
			}
		})
	}
}

func TestPropertyGapOnlyTilesExactly(t *testing.T) {
	for seed := int64(100); seed < 130; seed++ {
		rng := rand.New(rand.NewSource(seed))
		c := Constraints{MinWidth: 1 + rng.Intn(6), MinHeight: 1 + rng.Intn(3), Gap: 1 + rng.Intn(3)}
		tr, _ := randomTree(rng, 1+rng.Intn(20), c)
		outer := rect(0, 0, rng.Intn(160), rng.Intn(50))
		checkExact(t, tr, outer, fmt.Sprintf("seed %d gap %d", seed, c.Gap))
	}
}

// TestPropertyRandomOperationSequences is the acceptance criterion from the
// roadmap: no sequence of split/close/move/zoom/resize may produce an orphaned
// pane, a lost cell, or a layout that stops tiling exactly.
func TestPropertyRandomOperationSequences(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			c := randomConstraints(rng)
			tr := NewEmpty(c)
			outer := rect(0, 0, 20+rng.Intn(140), 6+rng.Intn(40))
			next := 0

			for step := 0; step < 150; step++ {
				leaves := tr.Leaves()
				splits := make([]ID, 0, len(tr.index))
				for id, n := range tr.index {
					if !n.isLeaf() {
						splits = append(splits, id)
					}
				}
				switch rng.Intn(10) {
				case 0, 1, 2, 3:
					id := ID(fmt.Sprintf("q%d", next))
					next++
					o := Columns
					if rng.Intn(2) == 1 {
						o = Rows
					}
					if err := tr.Add(id, o); err != nil {
						t.Fatalf("Add: %v", err)
					}
				case 4, 5:
					if len(leaves) > 0 {
						victim := leaves[rng.Intn(len(leaves))]
						if err := tr.Remove(victim); err != nil {
							t.Fatalf("Remove(%q): %v", victim, err)
						}
					}
				case 6:
					if len(splits) > 0 {
						s := splits[rng.Intn(len(splits))]
						delta := rng.Intn(61) - 30
						applied, err := tr.ResizeSplit(s, delta, outer)
						if err != nil && !errors.Is(err, ErrNoRoom) {
							t.Fatalf("ResizeSplit: %v", err)
						}
						if err == nil {
							if delta >= 0 && applied < 0 || delta <= 0 && applied > 0 {
								t.Fatalf("applied %d has the wrong sign for delta %d", applied, delta)
							}
							if abs(applied) > abs(delta) {
								t.Fatalf("applied %d overshot delta %d", applied, delta)
							}
						} else if applied != 0 {
							t.Fatalf("ErrNoRoom with applied = %d", applied)
						}
					}
				case 7:
					if len(leaves) > 0 {
						if err := tr.Zoom(leaves[rng.Intn(len(leaves))]); err != nil {
							t.Fatalf("Zoom: %v", err)
						}
					}
				case 8:
					tr.Unzoom()
				case 9:
					if len(leaves) > 0 {
						d := Dir(1 + rng.Intn(4))
						if err := tr.SetFocus(leaves[rng.Intn(len(leaves))]); err != nil {
							t.Fatalf("SetFocus: %v", err)
						}
						if _, err := tr.FocusDir(d, outer); err != nil {
							t.Fatalf("FocusDir: %v", err)
						}
					}
				}

				what := fmt.Sprintf("seed %d step %d constraints %+v", seed, step, c)
				// Structure.
				assertNoDanglingParents(t, tr)
				// Geometry, both zoomed and tiled.
				checkExact(t, tr, outer, what)
				if z, ok := tr.Zoomed(); ok {
					g := tr.Geometry(outer)
					if len(g) != 1 || g[z] != outer {
						t.Fatalf("%s: zoomed geometry = %v", what, g)
					}
				}
				// Focus is always a live leaf, or empty only when the tree is.
				if f := tr.Focus(); f == "" {
					if !tr.Empty() {
						t.Fatalf("%s: non-empty tree with no focus", what)
					}
				} else if !tr.IsLeaf(f) {
					t.Fatalf("%s: focus %q is not a leaf", what, f)
				}
				// Serialisation survives every state.
				b, err := tr.EncodeTree()
				if err != nil {
					t.Fatalf("%s: encode: %v", what, err)
				}
				rt, err := DecodeTree(b, c)
				if err != nil {
					t.Fatalf("%s: decode: %v", what, err)
				}
				b2, err := rt.EncodeTree()
				if err != nil {
					t.Fatalf("%s: re-encode: %v", what, err)
				}
				if string(b) != string(b2) {
					t.Fatalf("%s: round trip is not byte-equal:\n%s\n%s", what, b, b2)
				}
				if !sameGeometry(tr.Geometry(outer), rt.Geometry(outer)) {
					t.Fatalf("%s: round trip changed geometry", what)
				}
			}
		})
	}
}

// TestPropertyZoomRestoresExactly: zoom is a view flag, never a mutation, so
// unzoom must give back byte-identical rectangles however much zooming happened.
func TestPropertyZoomRestoresExactly(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 50; i++ {
		c := randomConstraints(rng)
		tr, ids := randomTree(rng, 2+rng.Intn(12), c)
		outer := rect(0, 0, 30+rng.Intn(100), 10+rng.Intn(30))
		before := tr.Geometry(outer)
		for j := 0; j < 5; j++ {
			if err := tr.Zoom(ids[rng.Intn(len(ids))]); err != nil {
				t.Fatal(err)
			}
		}
		tr.Unzoom()
		if !sameGeometry(before, tr.Geometry(outer)) {
			t.Fatalf("iteration %d: unzoom did not restore the exact geometry", i)
		}
	}
}

func sameGeometry(a, b map[ID]pane.Region) bool {
	if len(a) != len(b) {
		return false
	}
	for id, r := range a {
		if b[id] != r {
			return false
		}
	}
	return true
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func BenchmarkGeometry500Panes(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	tr, _ := randomTree(rng, 500, DefaultConstraints)
	outer := rect(0, 0, 3000, 900)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.Geometry(outer)
	}
}

// BenchmarkGeometryDeepTree is Geometry for a tree 200 splits deep: each pane
// splits the one before it, alternating orientation, which is the worst case
// for a recursive layout (#74). The minimum-span lookups are memoised per pass,
// so this must stay linear in the node count.
func BenchmarkGeometryDeepTree(b *testing.B) {
	c := Constraints{MinWidth: 1, MinHeight: 1}
	tr, err := New("p0", c)
	if err != nil {
		b.Fatal(err)
	}
	prev := ID("p0")
	for i := 1; i < 200; i++ {
		o := Columns
		if i%2 == 1 {
			o = Rows
		}
		id := ID(fmt.Sprintf("p%d", i))
		if err := tr.SplitRatio(prev, o, id, false, 0.1); err != nil {
			b.Fatal(err)
		}
		prev = id
	}
	outer := rect(0, 0, 3000, 900)
	b.ReportAllocs()
	for b.Loop() {
		tr.Geometry(outer)
	}
}
