package layout

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// flat is Constraints with no minimum and no divider: the easiest geometry to
// write expectations for by hand.
var flat = Constraints{MinWidth: 1, MinHeight: 1, Gap: 0}

func mustTree(t *testing.T, first ID, c Constraints) *Tree {
	t.Helper()
	tr, err := New(first, c)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return tr
}

func rect(x, y, w, h int) pane.Region {
	return pane.Region{X: x, Y: y, Width: w, Height: h}
}

// ---------------------------------------------------------------- tree shape

func TestNewSingleLeaf(t *testing.T) {
	tr := mustTree(t, "p0", flat)
	if got := tr.Leaves(); len(got) != 1 || got[0] != "p0" {
		t.Fatalf("Leaves() = %v", got)
	}
	if tr.Focus() != "p0" {
		t.Fatalf("Focus() = %q", tr.Focus())
	}
	if tr.Root() != "p0" {
		t.Fatalf("Root() = %q", tr.Root())
	}
	g := tr.Geometry(rect(0, 0, 80, 24))
	if len(g) != 1 || g["p0"] != rect(0, 0, 80, 24) {
		t.Fatalf("one-leaf geometry = %v", g)
	}
}

func TestSplitOrderAndFocus(t *testing.T) {
	tr := mustTree(t, "a", flat)
	if err := tr.Split("a", Columns, "b"); err != nil {
		t.Fatalf("split: %v", err)
	}
	if tr.Focus() != "b" {
		t.Fatalf("new pane did not take focus: %q", tr.Focus())
	}
	if got := tr.Leaves(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("reading order = %v, want [a b]", got)
	}
	if err := tr.SplitRatio("a", Rows, "c", true, 0.5); err != nil {
		t.Fatalf("split before: %v", err)
	}
	if got := tr.Leaves(); len(got) != 3 || got[0] != "c" || got[1] != "a" {
		t.Fatalf("before-split order = %v, want [c a b]", got)
	}
}

func TestSplitErrors(t *testing.T) {
	tr := mustTree(t, "a", flat)
	if err := tr.Split("a", Columns, "b"); err != nil {
		t.Fatal(err)
	}
	split := mustInfo(t, tr, "a").Parent

	for name, tc := range map[string]struct {
		run  func() error
		want error
	}{
		"missing target":  {func() error { return tr.Split("nope", Columns, "x") }, ErrNotFound},
		"target is split": {func() error { return tr.Split(split, Columns, "x") }, ErrNotLeaf},
		"duplicate id":    {func() error { return tr.Split("a", Columns, "b") }, ErrExists},
		"empty id":        {func() error { return tr.Split("a", Columns, "") }, ErrID},
		"bad orient":      {func() error { return tr.Split("a", Orient(9), "x") }, ErrOrient},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(tr.Leaves())
			err := tc.run()
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if after := len(tr.Leaves()); after != before {
				t.Fatalf("failed split mutated the tree: %d -> %d leaves", before, after)
			}
		})
	}
}

func mustInfo(t *testing.T, tr *Tree, id ID) Info {
	t.Helper()
	in, err := tr.Info(id)
	if err != nil {
		t.Fatalf("Info(%q): %v", id, err)
	}
	return in
}

func TestRemoveSiblingReclaimsSpace(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "b", Rows, "c")
	outer := rect(0, 0, 80, 24)

	if err := tr.Remove("b"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	g := tr.Geometry(outer)
	if len(g) != 2 {
		t.Fatalf("leaves after remove = %v", g)
	}
	// c inherited b's whole column: 40 wide, full height.
	if g["c"] != rect(40, 0, 40, 24) {
		t.Fatalf("c = %v, want %v", g["c"], rect(40, 0, 40, 24))
	}
	if g["a"] != rect(0, 0, 40, 24) {
		t.Fatalf("a = %v", g["a"])
	}
	// No dangling parent: every node's parent link resolves and the split that
	// held b is gone from the index.
	assertNoDanglingParents(t, tr)
}

func TestRemoveLastLeafEmptiesTree(t *testing.T) {
	tr := mustTree(t, "only", flat)
	if err := tr.Remove("only"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !tr.Empty() || tr.Len() != 0 || tr.Root() != "" || tr.Focus() != "" {
		t.Fatalf("tree not empty: len=%d root=%q focus=%q", tr.Len(), tr.Root(), tr.Focus())
	}
	if g := tr.Geometry(rect(0, 0, 80, 24)); len(g) != 0 {
		t.Fatalf("empty tree geometry = %v", g)
	}
	// It can be seeded again.
	if err := tr.Add("fresh", Columns); err != nil {
		t.Fatalf("Add after empty: %v", err)
	}
	if tr.Len() != 1 {
		t.Fatalf("len = %d", tr.Len())
	}
}

func TestRemoveFocusedAndZoomedFollows(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	if err := tr.Zoom("b"); err != nil {
		t.Fatal(err)
	}
	if err := tr.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tr.Zoomed(); ok {
		t.Fatal("zoom survived the removal of the zoomed pane")
	}
	if tr.Focus() != "a" {
		t.Fatalf("focus = %q, want a", tr.Focus())
	}
}

func TestRemoveErrors(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	if err := tr.Remove("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if err := tr.Remove(mustInfo(t, tr, "a").Parent); !errors.Is(err, ErrNotLeaf) {
		t.Fatalf("err = %v", err)
	}
}

func mustSplit(t *testing.T, tr *Tree, target ID, o Orient, id ID) {
	t.Helper()
	if err := tr.Split(target, o, id); err != nil {
		t.Fatalf("Split(%q, %v, %q): %v", target, o, id, err)
	}
}

func assertNoDanglingParents(t *testing.T, tr *Tree) {
	t.Helper()
	count := 0
	var walk func(n *node, parent *node)
	walk = func(n, parent *node) {
		count++
		if n.parent != parent {
			t.Fatalf("node %q parent link is wrong", n.id)
		}
		if got, ok := tr.index[n.id]; !ok || got != n {
			t.Fatalf("node %q missing from the index", n.id)
		}
		if n.isLeaf() {
			if n.b != nil {
				t.Fatalf("leaf %q has a second child", n.id)
			}
			return
		}
		if n.a == nil || n.b == nil {
			t.Fatalf("split %q has one child", n.id)
		}
		walk(n.a, n)
		walk(n.b, n)
	}
	if tr.root != nil {
		walk(tr.root, nil)
	}
	if count != len(tr.index) {
		t.Fatalf("index holds %d nodes, tree has %d (leaked node)", len(tr.index), count)
	}
}

// ---------------------------------------------------------------- geometry

func TestGeometryTable(t *testing.T) {
	type step struct {
		target ID
		o      Orient
		id     ID
	}
	cases := []struct {
		name  string
		c     Constraints
		steps []step
		outer pane.Region
		want  map[ID]pane.Region
	}{
		{
			name:  "even columns",
			c:     flat,
			steps: []step{{"a", Columns, "b"}},
			outer: rect(0, 0, 80, 24),
			want:  map[ID]pane.Region{"a": rect(0, 0, 40, 24), "b": rect(40, 0, 40, 24)},
		},
		{
			name:  "odd width rounds and the remainder goes to the second child",
			c:     flat,
			steps: []step{{"a", Columns, "b"}},
			outer: rect(0, 0, 81, 24),
			want:  map[ID]pane.Region{"a": rect(0, 0, 41, 24), "b": rect(41, 0, 40, 24)},
		},
		{
			name:  "odd height rows",
			c:     flat,
			steps: []step{{"a", Rows, "b"}},
			outer: rect(0, 0, 80, 25),
			want:  map[ID]pane.Region{"a": rect(0, 0, 80, 13), "b": rect(0, 13, 80, 12)},
		},
		{
			name:  "nested: split right column into rows",
			c:     flat,
			steps: []step{{"a", Columns, "b"}, {"b", Rows, "c"}},
			outer: rect(0, 0, 80, 24),
			want: map[ID]pane.Region{
				"a": rect(0, 0, 40, 24),
				"b": rect(40, 0, 40, 12),
				"c": rect(40, 12, 40, 12),
			},
		},
		{
			name:  "offset container is honoured",
			c:     flat,
			steps: []step{{"a", Rows, "b"}},
			outer: rect(5, 7, 10, 4),
			want:  map[ID]pane.Region{"a": rect(5, 7, 10, 2), "b": rect(5, 9, 10, 2)},
		},
		{
			name:  "single-cell gap between columns",
			c:     Constraints{MinWidth: 1, MinHeight: 1, Gap: 1},
			steps: []step{{"a", Columns, "b"}},
			outer: rect(0, 0, 11, 3),
			want:  map[ID]pane.Region{"a": rect(0, 0, 5, 3), "b": rect(6, 0, 5, 3)},
		},
		{
			name:  "minimums beat the ratio",
			c:     Constraints{MinWidth: 30, MinHeight: 1, Gap: 0},
			steps: []step{{"a", Columns, "b"}, {"b", Columns, "c"}},
			outer: rect(0, 0, 90, 10),
			want: map[ID]pane.Region{
				// a wants 45 but b|c need 60 together, so a is squeezed to 30.
				"a": rect(0, 0, 30, 10),
				"b": rect(30, 0, 30, 10),
				"c": rect(60, 0, 30, 10),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := mustTree(t, "a", tc.c)
			for _, s := range tc.steps {
				mustSplit(t, tr, s.target, s.o, s.id)
			}
			got := tr.Geometry(tc.outer)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d leaves, want %d: %v", len(got), len(tc.want), got)
			}
			for id, w := range tc.want {
				if got[id] != w {
					t.Errorf("%q = %v, want %v", id, got[id], w)
				}
			}
			assertExact(t, tr, tc.outer)
		})
	}
}

func TestMinimumsBeatRatioButNotTheContainer(t *testing.T) {
	// A ratio that would starve b|c is overridden: a is cut back to its own
	// minimum because the b|c subtree needs 2*30 of the 90 available.
	c := Constraints{MinWidth: 30, MinHeight: 1, Gap: 0}
	tr := mustTree(t, "a", c)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "b", Columns, "cc")
	if err := tr.SetRatio(mustInfo(t, tr, "a").Parent, 0.95); err != nil {
		t.Fatal(err)
	}
	g := tr.Geometry(rect(0, 0, 90, 10))
	if g["a"].Width != 30 {
		t.Fatalf("a width = %d, want 30 (clamped by b|c minimums)", g["a"].Width)
	}
	if g["b"].Width < 30 || g["cc"].Width < 30 {
		t.Fatalf("minimums violated: b=%d cc=%d", g["b"].Width, g["cc"].Width)
	}
}

func TestContainerSmallerThanMinimum(t *testing.T) {
	c := Constraints{MinWidth: 10, MinHeight: 3, Gap: 1}
	tr := mustTree(t, "a", c)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "b", Rows, "cc")

	for _, outer := range []pane.Region{
		rect(0, 0, 0, 0), rect(0, 0, 1, 1), rect(0, 0, 3, 2), rect(0, 0, 9, 2), rect(2, 3, 5, 1),
	} {
		if tr.Fits(outer) {
			t.Fatalf("Fits(%v) = true, want false", outer)
		}
		g := tr.Geometry(outer)
		if len(g) != 3 {
			t.Fatalf("outer %v: got %d leaves, want 3", outer, len(g))
		}
		for id, r := range g {
			if r.Width < 0 || r.Height < 0 {
				t.Fatalf("outer %v: %q has a negative dimension: %v", outer, id, r)
			}
		}
		// Exactness still holds: squeezing is allowed, lying about geometry is not.
		assertExact(t, tr, outer)
	}

	w, h := tr.MinSize()
	if w != 21 || h != 7 {
		t.Fatalf("MinSize = %dx%d, want 21x7", w, h)
	}
	if !tr.Fits(rect(0, 0, 21, 7)) {
		t.Fatal("Fits is false at exactly MinSize")
	}
}

func TestDeeplyNestedTreeTilesExactly(t *testing.T) {
	tr := mustTree(t, "p0", flat)
	const n = 400
	for i := 1; i < n; i++ {
		o := Columns
		if i%2 == 0 {
			o = Rows
		}
		mustSplit(t, tr, ID(fmt.Sprintf("p%d", i-1)), o, ID(fmt.Sprintf("p%d", i)))
	}
	if tr.Len() != n {
		t.Fatalf("len = %d, want %d", tr.Len(), n)
	}
	outer := rect(0, 0, 500, 400)
	assertExact(t, tr, outer)
	assertCovers(t, tr, outer)
	assertNoDanglingParents(t, tr)

	// And it unwinds without losing space.
	for i := n - 1; i > 0; i-- {
		if err := tr.Remove(ID(fmt.Sprintf("p%d", i))); err != nil {
			t.Fatalf("remove p%d: %v", i, err)
		}
	}
	g := tr.Geometry(outer)
	if len(g) != 1 || g["p0"] != outer {
		t.Fatalf("after unwinding, geometry = %v", g)
	}
	assertNoDanglingParents(t, tr)
}

// TestGeometryPassIsLinear guards the memo table in the geometry pass. A
// per-split subtree re-walk is quadratic, which only shows up at hundreds of
// panes — exactly the fleet size hv is for.
func TestGeometryPassIsLinear(t *testing.T) {
	work := func(n int) int {
		tr := mustTree(t, "p0", flat)
		for i := 1; i < n; i++ {
			mustSplit(t, tr, ID(fmt.Sprintf("p%d", i-1)), Columns, ID(fmt.Sprintf("p%d", i)))
		}
		visits := 0
		visitHook = func() { visits++ }
		defer func() { visitHook = nil }()
		tr.Nodes(rect(0, 0, 4000, 100))
		return visits
	}
	small, big := work(100), work(800)
	// Nodes grow 8x, so linear work grows ~8x. Quadratic would be ~64x.
	if big > small*16 {
		t.Fatalf("geometry pass looks superlinear: %d visits at 100 panes, %d at 800", small, big)
	}
	if nodes := 2*800 - 1; big > 4*nodes {
		t.Fatalf("%d visits for %d nodes is more than a constant per node", big, nodes)
	}
}

// ---------------------------------------------------------------- invariants

// assertExact checks the structural exactness contract on every node: a split's
// two children plus its divider exactly fill the split's own rectangle, and no
// child escapes its parent.
func assertExact(t *testing.T, tr *Tree, outer pane.Region) {
	t.Helper()
	all := tr.Nodes(outer)
	if tr.root == nil {
		return
	}
	if all[tr.root.id] != outer {
		t.Fatalf("root rect = %v, want the container %v", all[tr.root.id], outer)
	}
	gap := tr.c.Gap
	var walk func(n *node)
	walk = func(n *node) {
		r := all[n.id]
		if r.Width < 0 || r.Height < 0 {
			t.Fatalf("node %q has a negative dimension: %v", n.id, r)
		}
		if n.isLeaf() {
			return
		}
		ra, rb := all[n.a.id], all[n.b.id]
		used := gap
		if n.orient == Columns {
			if used > r.Width {
				used = r.Width
			}
			if ra.Width+used+rb.Width != r.Width {
				t.Fatalf("split %q: %d + %d gap + %d != %d", n.id, ra.Width, used, rb.Width, r.Width)
			}
			if ra.X != r.X || rb.X != r.X+ra.Width+used {
				t.Fatalf("split %q: children are not adjacent: %v %v in %v", n.id, ra, rb, r)
			}
			if ra.Y != r.Y || rb.Y != r.Y || ra.Height != r.Height || rb.Height != r.Height {
				t.Fatalf("split %q: columns do not span the full height: %v %v in %v", n.id, ra, rb, r)
			}
		} else {
			if used > r.Height {
				used = r.Height
			}
			if ra.Height+used+rb.Height != r.Height {
				t.Fatalf("split %q: %d + %d gap + %d != %d", n.id, ra.Height, used, rb.Height, r.Height)
			}
			if ra.Y != r.Y || rb.Y != r.Y+ra.Height+used {
				t.Fatalf("split %q: children are not adjacent: %v %v in %v", n.id, ra, rb, r)
			}
			if ra.X != r.X || rb.X != r.X || ra.Width != r.Width || rb.Width != r.Width {
				t.Fatalf("split %q: rows do not span the full width: %v %v in %v", n.id, ra, rb, r)
			}
		}
		walk(n.a)
		walk(n.b)
	}
	walk(tr.root)
}

// assertCovers paints every leaf onto a grid the size of the container and
// insists each cell is painted exactly once. It is the slow, dumb, total check:
// one overlap or one lost cell anywhere and it fails. Only valid with Gap == 0,
// where there are no divider cells to account for.
func assertCovers(t *testing.T, tr *Tree, outer pane.Region) {
	t.Helper()
	if tr.c.Gap != 0 {
		t.Fatalf("assertCovers needs Gap == 0")
	}
	grid := make([]ID, outer.Width*outer.Height)
	area := 0
	for id, r := range tr.TiledGeometry(outer) {
		if r.X < outer.X || r.Y < outer.Y ||
			r.X+r.Width > outer.X+outer.Width || r.Y+r.Height > outer.Y+outer.Height {
			t.Fatalf("leaf %q escapes the container: %v not in %v", id, r, outer)
		}
		area += r.Width * r.Height
		for y := r.Y; y < r.Y+r.Height; y++ {
			for x := r.X; x < r.X+r.Width; x++ {
				i := (y-outer.Y)*outer.Width + (x - outer.X)
				if grid[i] != "" {
					t.Fatalf("cell (%d,%d) is in both %q and %q", x, y, grid[i], id)
				}
				grid[i] = id
			}
		}
	}
	if area != outer.Width*outer.Height {
		t.Fatalf("leaf areas sum to %d, container is %d", area, outer.Width*outer.Height)
	}
	for i, id := range grid {
		if id == "" {
			t.Fatalf("cell %d of %v is in no leaf", i, outer)
		}
	}
}
