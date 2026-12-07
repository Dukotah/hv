package layout

import (
	"encoding/json"
	"errors"
	"math/rand"
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// This file is the adversarial pass over the lane: each test here exists
// because a claim in the package doc was asserted rather than demonstrated.

func spanAlong(r pane.Region, o Orient) int {
	if o == Columns {
		return r.Width
	}
	return r.Height
}

// MoveLeaf promises "either the whole move happens or none of it does". The
// float path used to remove from the source and THEN ask the destination to
// accept the id, so a destination collision deleted the pane from the set.
func TestMoveLeafRejectedMoveLosesNothing(t *testing.T) {
	cases := []struct {
		name string
		seed func(dst *Workspace)
	}{
		{"destination holds a tile with that id", func(dst *Workspace) {
			if err := dst.Tree.Add("inbox", Columns); err != nil {
				t.Fatal(err)
			}
		}},
		{"destination holds a float with that id", func(dst *Workspace) {
			if err := dst.AddFloat("inbox", pane.Region{Width: 2, Height: 2}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSet("a", DefaultConstraints)
			src := s.Active()
			if err := src.AddFloat("inbox", pane.Region{X: 3, Y: 4, Width: 20, Height: 6}); err != nil {
				t.Fatal(err)
			}
			dst, err := s.Add("b")
			if err != nil {
				t.Fatal(err)
			}
			tc.seed(dst)

			if err := s.MoveLeaf("inbox", "b", Columns); !errors.Is(err, ErrExists) {
				t.Fatalf("MoveLeaf err = %v, want ErrExists", err)
			}
			if !src.HasFloat("inbox") {
				t.Fatal("rejected move deleted the float from the source workspace")
			}
			if got := (src.Floats(pane.Region{Width: 80, Height: 24})[0].Rect); got != (pane.Region{X: 3, Y: 4, Width: 20, Height: 6}) {
				t.Fatalf("rejected move mutated the float rectangle: %v", got)
			}
		})
	}
}

// Same promise, tile path: a tile whose id collides in the destination must
// stay where it is.
func TestMoveLeafTileCollisionLosesNothing(t *testing.T) {
	s := NewSet("a", DefaultConstraints)
	if err := s.Active().Tree.Add("p1", Columns); err != nil {
		t.Fatal(err)
	}
	dst, err := s.Add("b")
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.Tree.Add("p1", Columns); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveLeaf("p1", "b", Columns); !errors.Is(err, ErrExists) {
		t.Fatalf("MoveLeaf err = %v, want ErrExists", err)
	}
	if !s.Active().Tree.IsLeaf("p1") {
		t.Fatal("rejected move deleted the tile from the source workspace")
	}
}

// A pane id addresses one pane in one session, so the same pane id in two
// workspaces is an inconsistent document: Panes() would list it twice and
// Remove would only ever find the first copy.
func TestDecodeRejectsSamePaneIDInTwoWorkspaces(t *testing.T) {
	cases := []struct {
		name string
		doc  Document
	}{
		{"tile in both", Document{
			Version: Version, Constraints: DefaultConstraints,
			Workspaces: []WorkspaceDoc{
				{Name: "a", Root: &NodeDoc{ID: "p1"}},
				{Name: "b", Root: &NodeDoc{ID: "p1"}},
			},
		}},
		{"tile here, float there", Document{
			Version: Version, Constraints: DefaultConstraints,
			Workspaces: []WorkspaceDoc{
				{Name: "a", Root: &NodeDoc{ID: "p1"}},
				{Name: "b", Root: &NodeDoc{ID: "p2"}, Floats: []Float{{ID: "p1", Rect: pane.Region{Width: 4, Height: 4}}}},
			},
		}},
		{"float in both", Document{
			Version: Version, Constraints: DefaultConstraints,
			Workspaces: []WorkspaceDoc{
				{Name: "a", Floats: []Float{{ID: "f", Rect: pane.Region{Width: 4, Height: 4}}}},
				{Name: "b", Floats: []Float{{ID: "f", Rect: pane.Region{Width: 4, Height: 4}}}},
			},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.doc)
			if err != nil {
				t.Fatal(err)
			}
			s, err := Decode(raw)
			if !errors.Is(err, ErrDocument) {
				t.Fatalf("Decode err = %v (set %v), want ErrDocument", err, s)
			}
		})
	}
}

// Generated split ids are per-tree, so "@1" legitimately appears in every
// workspace. The duplicate-pane rule must not reject that.
func TestDecodeAllowsTheSameSplitIDInTwoWorkspaces(t *testing.T) {
	s := NewSet("a", DefaultConstraints)
	if err := s.Active().Tree.Add("p1", Columns); err != nil {
		t.Fatal(err)
	}
	if err := s.Active().Tree.Add("p2", Columns); err != nil {
		t.Fatal(err)
	}
	b, err := s.Add("b")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Tree.Add("p3", Columns); err != nil {
		t.Fatal(err)
	}
	if err := b.Tree.Add("p4", Columns); err != nil {
		t.Fatal(err)
	}
	if got := s.Active().Tree.Root(); got != b.Tree.Root() {
		t.Fatalf("precondition: wanted the same generated split id in both workspaces, got %q and %q", got, b.Tree.Root())
	}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(raw); err != nil {
		t.Fatalf("Decode rejected a legitimate set whose workspaces share a split id: %v", err)
	}
}

// ResizeSplit/ResizeBorder document the returned delta as "what was applied".
// Check it against the geometry instead of against the ratio arithmetic that
// produced it, since a rounding mismatch between the two would be invisible to
// a test that only reads the return value.
func TestResizeAppliedDeltaMatchesGeometry(t *testing.T) {
	moved := 0
	for seed := int64(1); seed <= 250; seed++ {
		rng := rand.New(rand.NewSource(seed))
		c := randomConstraints(rng)
		tr, _ := randomTree(rng, 2+rng.Intn(6), c)
		outer := pane.Region{Width: 20 + rng.Intn(200), Height: 10 + rng.Intn(60)}

		var splits []ID
		for _, id := range sortedIDs(tr) {
			if !tr.IsLeaf(id) {
				splits = append(splits, id)
			}
		}
		if len(splits) == 0 {
			continue
		}
		sp := splits[rng.Intn(len(splits))]
		in, err := tr.Info(sp)
		if err != nil {
			t.Fatal(err)
		}
		before := tr.Nodes(outer)[in.A]
		applied, err := tr.ResizeSplit(sp, rng.Intn(21)-10, outer)
		if errors.Is(err, ErrNoRoom) {
			if applied != 0 {
				t.Fatalf("seed %d: ErrNoRoom reported applied=%d, want 0", seed, applied)
			}
			if got := tr.Nodes(outer)[in.A]; got != before {
				t.Fatalf("seed %d: ErrNoRoom still moved the divider: %v -> %v", seed, before, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		after := tr.Nodes(outer)[in.A]
		if got := spanAlong(after, in.Orient) - spanAlong(before, in.Orient); got != applied {
			t.Fatalf("seed %d split %q: reported applied=%d, first child actually moved %d (%d -> %d)",
				seed, sp, applied, got, spanAlong(before, in.Orient), spanAlong(after, in.Orient))
		}
		if applied != 0 {
			moved++
		}
	}
	if moved < 50 {
		t.Fatalf("only %d of 250 cases actually moved a divider; the test is not exercising the path", moved)
	}
}

// Long random sequences of border drags and fractional resizes must never
// break exactness and never squeeze a pane below its minimum in a container
// that fits. Resize is the operation most likely to do so, because it is the
// only one that writes a ratio from a measured span.
func TestResizeSequencesStayExactAndAboveMinimums(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		c := randomConstraints(rng)
		tr, ids := randomTree(rng, 2+rng.Intn(8), c)
		outer := pane.Region{X: rng.Intn(5), Y: rng.Intn(5), Width: 40 + rng.Intn(160), Height: 20 + rng.Intn(40)}
		for step := 0; step < 40; step++ {
			switch rng.Intn(3) {
			case 0:
				tr.ResizeBorder(ids[rng.Intn(len(ids))], Dir(1+rng.Intn(4)), rng.Intn(31)-15, outer)
			case 1:
				var splits []ID
				for _, id := range sortedIDs(tr) {
					if !tr.IsLeaf(id) {
						splits = append(splits, id)
					}
				}
				if len(splits) > 0 {
					tr.ResizeSplitFraction(splits[rng.Intn(len(splits))], rng.Float64()-0.5, outer)
				}
			default:
				// A resize measured against one container, rendered in another,
				// is the realistic case: the client resizes between keystrokes.
				checkExact(t, tr, pane.Region{Width: 1 + rng.Intn(300), Height: 1 + rng.Intn(100)}, "foreign container")
			}
			checkExact(t, tr, outer, "after resize")
		}
	}
}

// sortedIDs gives a deterministic walk over a tree's nodes; ranging a map here
// would make a property failure unreproducible from its seed.
func sortedIDs(t *Tree) []ID {
	out := append([]ID(nil), t.Leaves()...)
	all := t.Nodes(pane.Region{Width: 1000, Height: 1000})
	seen := map[ID]bool{}
	for _, id := range out {
		seen[id] = true
	}
	rest := make([]ID, 0, len(all))
	for id := range all {
		if !seen[id] {
			rest = append(rest, id)
		}
	}
	// Nodes() ids are generated "@n"; sort them by their position in a
	// depth-first walk so the order is stable.
	for i := 0; i < len(rest); i++ {
		for j := i + 1; j < len(rest); j++ {
			if rest[j] < rest[i] {
				rest[i], rest[j] = rest[j], rest[i]
			}
		}
	}
	return append(out, rest...)
}

// Independent total-cover check WITH dividers: leaf cells and divider cells
// must partition the container exactly. The suite's own gap check is
// structural only, so this one paints the grid instead.
func TestGapLayoutPartitionsEveryCell(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		c := Constraints{MinWidth: 1 + rng.Intn(5), MinHeight: 1 + rng.Intn(3), Gap: 1 + rng.Intn(3)}
		tr, _ := randomTree(rng, 1+rng.Intn(12), c)
		outer := pane.Region{X: 2, Y: 1, Width: 1 + rng.Intn(120), Height: 1 + rng.Intn(50)}

		all := tr.Nodes(outer)
		owner := map[[2]int]ID{}
		for _, id := range tr.Leaves() {
			r := all[id]
			for y := r.Y; y < r.Y+r.Height; y++ {
				for x := r.X; x < r.X+r.Width; x++ {
					if prev, dup := owner[[2]int{x, y}]; dup {
						t.Fatalf("seed %d: cell (%d,%d) claimed by %q and %q", seed, x, y, prev, id)
					}
					owner[[2]int{x, y}] = id
				}
			}
		}
		// Every uncovered cell must be inside some split's divider band.
		for y := outer.Y; y < outer.Y+outer.Height; y++ {
			for x := outer.X; x < outer.X+outer.Width; x++ {
				if _, ok := owner[[2]int{x, y}]; ok {
					continue
				}
				if !inSomeDivider(tr, all, x, y) {
					t.Fatalf("seed %d: cell (%d,%d) in %v belongs to no leaf and no divider", seed, x, y, outer)
				}
			}
		}
	}
}

func inSomeDivider(t *Tree, all map[ID]pane.Region, x, y int) bool {
	for id, r := range all {
		if t.IsLeaf(id) {
			continue
		}
		in, err := t.Info(id)
		if err != nil {
			continue
		}
		ra := all[in.A]
		if in.Orient == Columns {
			lo, hi := ra.X+ra.Width, ra.X+ra.Width+minInt(t.c.Gap, r.Width)
			if x >= lo && x < hi && y >= r.Y && y < r.Y+r.Height {
				return true
			}
			continue
		}
		lo, hi := ra.Y+ra.Height, ra.Y+ra.Height+minInt(t.c.Gap, r.Height)
		if y >= lo && y < hi && x >= r.X && x < r.X+r.Width {
			return true
		}
	}
	return false
}

// Unzoom must restore the rectangles byte-identically after arbitrary
// intervening mutations to OTHER panes, not just after a bare zoom/unzoom.
func TestUnzoomRestoresGeometryAfterOtherMutations(t *testing.T) {
	c := Constraints{MinWidth: 3, MinHeight: 1, Gap: 1}
	tr, ids := randomTree(rand.New(rand.NewSource(7)), 8, c)
	outer := pane.Region{Width: 120, Height: 40}
	before := tr.TiledGeometry(outer)

	if err := tr.Zoom(ids[3]); err != nil {
		t.Fatal(err)
	}
	g := tr.Geometry(outer)
	if len(g) != 1 || g[ids[3]] != outer {
		t.Fatalf("zoomed geometry = %v, want only %q covering %v", g, ids[3], outer)
	}
	// Mutations that do not change the tree's shape must not change the
	// restored tiling either.
	tr.FocusNext()
	tr.FocusPrev()
	if _, err := tr.Rect(ids[0], outer); err != nil {
		t.Fatal(err)
	}
	tr.Unzoom()

	after := tr.TiledGeometry(outer)
	if len(after) != len(before) {
		t.Fatalf("unzoom changed the leaf count: %d -> %d", len(before), len(after))
	}
	for id, r := range before {
		if after[id] != r {
			t.Fatalf("unzoom did not restore %q: %v -> %v", id, r, after[id])
		}
	}
}
