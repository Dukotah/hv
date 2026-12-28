package layout

import (
	"errors"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

func TestSetStartsWithOneActiveWorkspace(t *testing.T) {
	s := NewSet("main", flat)
	if s.Len() != 1 || s.ActiveIndex() != 0 || s.Active().Name != "main" {
		t.Fatalf("set = %+v", s.Names())
	}
	if !s.Active().Tree.Empty() {
		t.Fatal("new workspace should start empty")
	}
	if got := s.Constraints(); got != flat {
		t.Fatalf("constraints = %+v", got)
	}
}

func TestWorkspacesAreIndependent(t *testing.T) {
	s := NewSet("one", flat)
	if err := s.Active().Tree.Add("a", Columns); err != nil {
		t.Fatal(err)
	}
	two, err := s.Add("two")
	if err != nil {
		t.Fatal(err)
	}
	if err := two.Tree.Add("b", Columns); err != nil {
		t.Fatal(err)
	}
	if err := two.Tree.Add("cc", Rows); err != nil {
		t.Fatal(err)
	}
	outer := rect(0, 0, 40, 10)

	// Each workspace tiles its own container with only its own panes.
	g1, _ := s.Active().Geometry(outer)
	if len(g1) != 1 || g1["a"] != outer {
		t.Fatalf("workspace one geometry = %v", g1)
	}
	g2, _ := two.Geometry(outer)
	if len(g2) != 2 || g2["b"] != rect(0, 0, 40, 5) || g2["cc"] != rect(0, 5, 40, 5) {
		t.Fatalf("workspace two geometry = %v", g2)
	}

	if err := s.Activate("two"); err != nil {
		t.Fatal(err)
	}
	if s.Active().Name != "two" {
		t.Fatalf("active = %q", s.Active().Name)
	}
	if got := s.Panes(); len(got) != 3 {
		t.Fatalf("set panes = %v", got)
	}
}

func TestSetErrors(t *testing.T) {
	s := NewSet("main", flat)
	if _, err := s.Add("main"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.Add(""); !errors.Is(err, ErrID) {
		t.Fatalf("empty name: %v", err)
	}
	if _, err := s.Workspace("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := s.Activate("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("activate missing: %v", err)
	}
	if err := s.ActivateIndex(5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("activate index: %v", err)
	}
	if err := s.RemoveWorkspace("main"); err == nil {
		t.Fatal("removing the last workspace should fail")
	}
	if _, err := s.Add("second"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveWorkspace("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove missing: %v", err)
	}
}

func TestRemoveWorkspaceKeepsActiveValid(t *testing.T) {
	s := NewSet("a", flat)
	for _, n := range []string{"b", "cc", "d"} {
		if _, err := s.Add(n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Activate("d"); err != nil {
		t.Fatal(err)
	}
	// Removing an earlier workspace shifts the active index to follow the name.
	if err := s.RemoveWorkspace("b"); err != nil {
		t.Fatal(err)
	}
	if s.Active().Name != "d" {
		t.Fatalf("active = %q, want d", s.Active().Name)
	}
	// Removing the active one lands on a real workspace.
	if err := s.RemoveWorkspace("d"); err != nil {
		t.Fatal(err)
	}
	if s.ActiveIndex() >= s.Len() {
		t.Fatalf("active index %d out of range (%d workspaces)", s.ActiveIndex(), s.Len())
	}
	if s.Active() == nil {
		t.Fatal("nil active workspace")
	}
	if err := s.ActivateIndex(0); err != nil {
		t.Fatal(err)
	}
}

func TestMoveLeafBetweenWorkspaces(t *testing.T) {
	s := NewSet("one", flat)
	one := s.Active()
	if err := one.Tree.Add("a", Columns); err != nil {
		t.Fatal(err)
	}
	if err := one.Tree.Add("b", Columns); err != nil {
		t.Fatal(err)
	}
	two, err := s.Add("two")
	if err != nil {
		t.Fatal(err)
	}
	outer := rect(0, 0, 40, 10)

	// Into an EMPTY workspace: the pane becomes its only tile.
	if err := s.MoveLeaf("b", "two", Columns); err != nil {
		t.Fatalf("move: %v", err)
	}
	if one.Tree.Has("b") {
		t.Fatal("source still holds the pane")
	}
	if !two.Tree.IsLeaf("b") {
		t.Fatal("destination does not hold the pane")
	}
	// The source reclaimed the space.
	if g, _ := one.Geometry(outer); g["a"] != outer {
		t.Fatalf("source did not reclaim space: %v", g)
	}
	if g, _ := two.Geometry(outer); g["b"] != outer {
		t.Fatalf("destination geometry = %v", g)
	}

	// Into a NON-empty workspace: it splits the destination's focused tile.
	if err := one.Tree.Add("cc", Rows); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveLeaf("cc", "two", Rows); err != nil {
		t.Fatalf("move into non-empty: %v", err)
	}
	g, _ := two.Geometry(outer)
	if g["b"] != rect(0, 0, 40, 5) || g["cc"] != rect(0, 5, 40, 5) {
		t.Fatalf("destination tiling = %v", g)
	}
	assertNoDanglingParents(t, one.Tree)
	assertNoDanglingParents(t, two.Tree)

	// Moving within the same workspace is a no-op, not a corruption.
	before, _ := two.Geometry(outer)
	if err := s.MoveLeaf("b", "two", Columns); err != nil {
		t.Fatalf("same-workspace move: %v", err)
	}
	if after, _ := two.Geometry(outer); !sameGeometry(before, after) {
		t.Fatal("same-workspace move changed the layout")
	}
}

func TestMoveLeafErrors(t *testing.T) {
	s := NewSet("one", flat)
	if err := s.Active().Tree.Add("a", Columns); err != nil {
		t.Fatal(err)
	}
	if err := s.Active().Tree.Add("b", Columns); err != nil {
		t.Fatal(err)
	}
	two, err := s.Add("two")
	if err != nil {
		t.Fatal(err)
	}
	if err := two.Tree.Add("x", Columns); err != nil {
		t.Fatal(err)
	}

	if err := s.MoveLeaf("a", "nope", Columns); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing workspace: %v", err)
	}
	if err := s.MoveLeaf("ghost", "two", Columns); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing pane: %v", err)
	}
	if err := s.MoveLeaf("a", "two", Orient(0)); !errors.Is(err, ErrOrient) {
		t.Fatalf("bad orient into non-empty: %v", err)
	}
	// A refused move leaves both workspaces untouched.
	if !s.Active().Tree.Has("a") || two.Tree.Has("a") {
		t.Fatal("a refused move moved the pane anyway")
	}
	// An id already present in the destination is refused.
	if err := two.Tree.Split("x", Columns, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveLeaf("a", "two", Columns); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate id: %v", err)
	}
	// A split id is an id in use, but it is not a pane that can be moved.
	if err := s.MoveLeaf(s.Active().Tree.Root(), "two", Columns); !errors.Is(err, ErrNotLeaf) {
		t.Fatalf("moving a split: %v", err)
	}
}

// ---------------------------------------------------------------- floats

func TestFloatsStackAndClamp(t *testing.T) {
	s := NewSet("main", flat)
	w := s.Active()
	if err := w.Tree.Add("tile", Columns); err != nil {
		t.Fatal(err)
	}
	outer := rect(0, 0, 40, 12)

	if err := w.AddFloat("inbox", rect(2, 2, 20, 6)); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("help", rect(5, 3, 10, 4)); err != nil {
		t.Fatal(err)
	}
	if got := w.FloatIDs(); len(got) != 2 || got[0] != "inbox" || got[1] != "help" {
		t.Fatalf("stack = %v, want inbox then help", got)
	}

	// Floats do not disturb the tiling at all.
	rects, order := w.Geometry(outer)
	if rects["tile"] != outer {
		t.Fatalf("float disturbed the tiling: %v", rects["tile"])
	}
	if len(order) != 3 || order[0] != "tile" || order[1] != "inbox" || order[2] != "help" {
		t.Fatalf("paint order = %v", order)
	}

	// Raise and lower reorder the stack without touching geometry.
	if err := w.RaiseFloat("inbox"); err != nil {
		t.Fatal(err)
	}
	if got := w.FloatIDs(); got[1] != "inbox" {
		t.Fatalf("raise = %v", got)
	}
	if err := w.LowerFloat("inbox"); err != nil {
		t.Fatal(err)
	}
	if got := w.FloatIDs(); got[0] != "inbox" {
		t.Fatalf("lower = %v", got)
	}

	// Clamping: a float bigger than, or pushed outside, the container is kept
	// inside it, shrinking before moving, and the wanted rectangle survives.
	if err := w.SetFloatRect("inbox", rect(35, 10, 50, 40)); err != nil {
		t.Fatal(err)
	}
	small := rect(0, 0, 20, 8)
	got := w.Floats(small)[0].Rect
	if got != rect(0, 0, 20, 8) {
		t.Fatalf("clamped = %v, want the whole small container", got)
	}
	// Growing the container back restores the wanted geometry.
	if got := w.Floats(rect(0, 0, 200, 100))[0].Rect; got != rect(35, 10, 50, 40) {
		t.Fatalf("restored = %v, want the wanted rect", got)
	}
	// Offset containers clamp to the offset, not to the origin.
	if got := w.Floats(rect(10, 5, 30, 20))[0].Rect; got.X < 10 || got.Y < 5 ||
		got.X+got.Width > 40 || got.Y+got.Height > 25 {
		t.Fatalf("offset clamp = %v", got)
	}

	// Move and resize are relative and never shrink below 1x1.
	if err := w.MoveFloat("help", -100, -100); err != nil {
		t.Fatal(err)
	}
	if err := w.ResizeFloat("help", -500, -500); err != nil {
		t.Fatal(err)
	}
	for _, f := range w.Floats(outer) {
		if f.Rect.Width < 1 || f.Rect.Height < 1 {
			t.Fatalf("float %q collapsed: %v", f.ID, f.Rect)
		}
		if f.Rect.X < outer.X || f.Rect.Y < outer.Y {
			t.Fatalf("float %q escaped: %v", f.ID, f.Rect)
		}
	}
}

func TestFloatFocusAndRemoval(t *testing.T) {
	s := NewSet("main", flat)
	w := s.Active()
	if err := w.Tree.Add("tile", Columns); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("inbox", rect(1, 1, 10, 5)); err != nil {
		t.Fatal(err)
	}
	if w.Focus() != "inbox" {
		t.Fatalf("a new float should take focus, got %q", w.Focus())
	}
	if err := w.SetFocus("tile"); err != nil {
		t.Fatal(err)
	}
	if w.Focus() != "tile" {
		t.Fatalf("focus = %q", w.Focus())
	}
	if err := w.SetFocus("inbox"); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove("inbox"); err != nil {
		t.Fatal(err)
	}
	if w.Focus() != "tile" {
		t.Fatalf("focus after removing the focused float = %q", w.Focus())
	}
	if w.HasFloat("inbox") || w.Has("inbox") {
		t.Fatal("float survived removal")
	}
	if got := w.Panes(); len(got) != 1 || got[0] != "tile" {
		t.Fatalf("panes = %v", got)
	}
	if err := w.Remove("tile"); err != nil {
		t.Fatal(err)
	}
	if !w.Tree.Empty() {
		t.Fatal("tree should be empty")
	}
}

func TestFloatErrors(t *testing.T) {
	s := NewSet("main", flat)
	w := s.Active()
	if err := w.Tree.Add("tile", Columns); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("", rect(0, 0, 1, 1)); !errors.Is(err, ErrID) {
		t.Fatalf("empty id: %v", err)
	}
	if err := w.AddFloat("tile", rect(0, 0, 1, 1)); !errors.Is(err, ErrExists) {
		t.Fatalf("id already a tile: %v", err)
	}
	if err := w.AddFloat("f", rect(0, 0, 1, 1)); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("f", rect(0, 0, 1, 1)); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate float: %v", err)
	}
	for name, err := range map[string]error{
		"remove":  w.RemoveFloat("ghost"),
		"setrect": w.SetFloatRect("ghost", rect(0, 0, 1, 1)),
		"move":    w.MoveFloat("ghost", 1, 1),
		"resize":  w.ResizeFloat("ghost", 1, 1),
		"raise":   w.RaiseFloat("ghost"),
		"lower":   w.LowerFloat("ghost"),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s(ghost) = %v, want ErrNotFound", name, err)
		}
	}
	if err := w.SetFocus("ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("focus ghost: %v", err)
	}
}

func TestMoveFloatBetweenWorkspaces(t *testing.T) {
	s := NewSet("one", flat)
	one := s.Active()
	two, err := s.Add("two")
	if err != nil {
		t.Fatal(err)
	}
	want := rect(4, 2, 12, 6)
	if err := one.AddFloat("inbox", want); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveLeaf("inbox", "two", Columns); err != nil {
		t.Fatalf("move float: %v", err)
	}
	if one.HasFloat("inbox") {
		t.Fatal("source still holds the float")
	}
	fs := two.Floats(rect(0, 0, 100, 40))
	if len(fs) != 1 || fs[0].ID != "inbox" || fs[0].Rect != want {
		t.Fatalf("destination floats = %v", fs)
	}
	if _, ok := s.Find("inbox"); !ok {
		t.Fatal("Find lost the float")
	}
	if _, ok := s.Find("nothing"); ok {
		t.Fatal("Find invented a pane")
	}
}

func TestZoomedWorkspaceStillPaintsFloats(t *testing.T) {
	s := NewSet("main", flat)
	w := s.Active()
	if err := w.Tree.Add("a", Columns); err != nil {
		t.Fatal(err)
	}
	if err := w.Tree.Add("b", Columns); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("inbox", rect(1, 1, 5, 3)); err != nil {
		t.Fatal(err)
	}
	if err := w.Tree.Zoom("a"); err != nil {
		t.Fatal(err)
	}
	outer := rect(0, 0, 20, 8)
	rects, order := w.Geometry(outer)
	if len(order) != 2 || order[0] != "a" || order[1] != "inbox" {
		t.Fatalf("zoomed paint order = %v", order)
	}
	if rects["a"] != outer {
		t.Fatalf("zoomed tile = %v", rects["a"])
	}
	if _, hidden := rects["b"]; hidden {
		t.Fatal("the hidden tile still has a rectangle")
	}
}

func TestClampRectNeverEscapes(t *testing.T) {
	outer := rect(5, 5, 10, 10)
	for _, r := range []pane.Region{
		rect(0, 0, 1, 1), rect(100, 100, 1, 1), rect(-20, -20, 50, 50), rect(5, 5, 10, 10), {},
	} {
		got := clampRect(r, outer)
		if got.X < outer.X || got.Y < outer.Y ||
			got.X+got.Width > outer.X+outer.Width || got.Y+got.Height > outer.Y+outer.Height {
			t.Fatalf("clampRect(%v) = %v escapes %v", r, got, outer)
		}
	}
	// A zero-size container clamps everything to a point inside it.
	if got := clampRect(rect(3, 3, 9, 9), rect(0, 0, 0, 0)); got != rect(0, 0, 0, 0) {
		t.Fatalf("degenerate clamp = %v", got)
	}
}

func TestRenameWorkspace(t *testing.T) {
	s := NewSet("main", flat)
	if _, err := s.Add("build"); err != nil {
		t.Fatal(err)
	}
	if err := s.Active().Tree.Add("a", Columns); err != nil {
		t.Fatal(err)
	}

	// Rename active workspace preserves order, panes, and active index.
	if err := s.RenameWorkspace("main", "code"); err != nil {
		t.Fatalf("rename active: %v", err)
	}
	if s.Active().Name != "code" || s.ActiveIndex() != 0 {
		t.Fatalf("active = %q (%d), want code (0)", s.Active().Name, s.ActiveIndex())
	}
	if got := s.Names(); len(got) != 2 || got[0] != "code" || got[1] != "build" {
		t.Fatalf("names = %v, want [code build]", got)
	}
	if _, err := s.Workspace("main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old name still found: %v", err)
	}
	if w, err := s.Workspace("code"); err != nil || !w.Tree.IsLeaf("a") {
		t.Fatalf("renamed workspace lost its panes: %v", err)
	}

	// Idempotent rename to the same name is a no-op.
	if err := s.RenameWorkspace("code", "code"); err != nil {
		t.Fatalf("same-name rename: %v", err)
	}

	// Error cases leave the set untouched.
	if err := s.RenameWorkspace("code", ""); !errors.Is(err, ErrID) {
		t.Fatalf("empty new name: %v", err)
	}
	if err := s.RenameWorkspace("ghost", "other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing old name: %v", err)
	}
	if err := s.RenameWorkspace("code", "build"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate new name: %v", err)
	}

	// Renamed workspaces survive Encode/Decode.
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	dec, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := dec.Names(); len(got) != 2 || got[0] != "code" || got[1] != "build" {
		t.Fatalf("decoded names = %v, want [code build]", got)
	}
}
