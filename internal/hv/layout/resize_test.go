package layout

import (
	"errors"
	"testing"

	"github.com/Dukotah/hv/internal/hv/pane"
)

func TestResizeSplitClamps(t *testing.T) {
	c := Constraints{MinWidth: 10, MinHeight: 2, Gap: 0}
	outer := rect(0, 0, 80, 24)

	cases := []struct {
		name        string
		delta       int
		wantApplied int
		wantFirstW  int
		wantErr     error
	}{
		{name: "nudge right", delta: 5, wantApplied: 5, wantFirstW: 45},
		{name: "nudge left", delta: -5, wantApplied: -5, wantFirstW: 35},
		{name: "zero is a no-op", delta: 0, wantApplied: 0, wantFirstW: 40},
		// 80 wide, min 10 each: the divider may travel to 10 or to 70, no further.
		{name: "over-large grow clamps to the limit, not partially", delta: 1000, wantApplied: 30, wantFirstW: 70},
		{name: "over-large shrink clamps", delta: -1000, wantApplied: -30, wantFirstW: 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := mustTree(t, "a", c)
			mustSplit(t, tr, "a", Columns, "b")
			split := mustInfo(t, tr, "a").Parent

			applied, err := tr.ResizeSplit(split, tc.delta, outer)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if applied != tc.wantApplied {
				t.Fatalf("applied = %d, want %d", applied, tc.wantApplied)
			}
			g := tr.Geometry(outer)
			if g["a"].Width != tc.wantFirstW {
				t.Fatalf("a width = %d, want %d", g["a"].Width, tc.wantFirstW)
			}
			if g["a"].Width+g["b"].Width != outer.Width {
				t.Fatalf("resize lost space: %d + %d != %d", g["a"].Width, g["b"].Width, outer.Width)
			}
			assertExact(t, tr, outer)
			assertCovers(t, tr, outer)
		})
	}
}

func TestResizeAtTheLimitIsNoRoomAndChangesNothing(t *testing.T) {
	c := Constraints{MinWidth: 10, MinHeight: 2, Gap: 0}
	outer := rect(0, 0, 20, 10) // exactly two minimum-width panes
	tr := mustTree(t, "a", c)
	mustSplit(t, tr, "a", Columns, "b")
	split := mustInfo(t, tr, "a").Parent

	before := tr.Geometry(outer)
	for _, d := range []int{1, -1, 50, -50} {
		applied, err := tr.ResizeSplit(split, d, outer)
		if !errors.Is(err, ErrNoRoom) {
			t.Fatalf("delta %d: err = %v, want ErrNoRoom", d, err)
		}
		if applied != 0 {
			t.Fatalf("delta %d: applied %d, want 0", d, applied)
		}
	}
	after := tr.Geometry(outer)
	for id, r := range before {
		if after[id] != r {
			t.Fatalf("%q moved on a refused resize: %v -> %v", id, r, after[id])
		}
	}
}

// TestResizeRespectsNestedMinimums is the bug this design exists to prevent:
// dragging a top-level divider must not squeeze a pane three levels down below
// its minimum.
func TestResizeRespectsNestedMinimums(t *testing.T) {
	c := Constraints{MinWidth: 10, MinHeight: 2, Gap: 0}
	outer := rect(0, 0, 100, 10)
	tr := mustTree(t, "a", c)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "b", Columns, "cc")
	mustSplit(t, tr, "cc", Columns, "d") // b | cc | d all live right of a
	root := tr.Root()

	applied, err := tr.ResizeSplit(root, 1000, outer)
	if err != nil {
		t.Fatalf("resize: %v", err)
	}
	g := tr.Geometry(outer)
	// Right subtree holds three panes, so a may grow to at most 100-30 = 70.
	if g["a"].Width != 70 {
		t.Fatalf("a width = %d, want 70 (applied %d)", g["a"].Width, applied)
	}
	for _, id := range []ID{"a", "b", "cc", "d"} {
		if g[id].Width < c.MinWidth {
			t.Fatalf("%q is %d wide, below the minimum %d", id, g[id].Width, c.MinWidth)
		}
	}
	assertCovers(t, tr, outer)
}

func TestResizeSplitFraction(t *testing.T) {
	c := Constraints{MinWidth: 2, MinHeight: 1, Gap: 0}
	outer := rect(0, 0, 100, 20)
	tr := mustTree(t, "a", c)
	mustSplit(t, tr, "a", Columns, "b")
	split := tr.Root()

	applied, err := tr.ResizeSplitFraction(split, 0.10, outer)
	if err != nil {
		t.Fatalf("resize: %v", err)
	}
	if applied != 10 {
		t.Fatalf("applied = %d, want 10", applied)
	}
	if w := tr.Geometry(outer)["a"].Width; w != 60 {
		t.Fatalf("a width = %d, want 60", w)
	}
	// A fraction too small to be a whole cell still moves one cell, so a repeated
	// keybinding is never a silent no-op.
	if applied, err = tr.ResizeSplitFraction(split, -0.001, outer); err != nil || applied != -1 {
		t.Fatalf("tiny negative fraction: applied %d err %v, want -1 nil", applied, err)
	}
}

func TestResizeErrors(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	outer := rect(0, 0, 80, 24)

	if _, err := tr.ResizeSplit("nope", 1, outer); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if _, err := tr.ResizeSplit("a", 1, outer); !errors.Is(err, ErrNotSplit) {
		t.Fatalf("err = %v", err)
	}
	if err := tr.SetRatio("a", 0.3); !errors.Is(err, ErrNotSplit) {
		t.Fatalf("err = %v", err)
	}
	if _, err := tr.ResizeSplitFraction("a", 0.1, outer); !errors.Is(err, ErrNotSplit) {
		t.Fatalf("err = %v", err)
	}
}

func TestBorderSplitAndResizeBorder(t *testing.T) {
	// a | (b over c)
	c := Constraints{MinWidth: 4, MinHeight: 1, Gap: 0}
	outer := rect(0, 0, 40, 10)
	tr := mustTree(t, "a", c)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "b", Rows, "cc")
	root := tr.Root()

	// a has a border on its right only.
	if id, grow, err := tr.BorderSplit("a", Right); err != nil || id != root || !grow {
		t.Fatalf("BorderSplit(a, Right) = %q %v %v", id, grow, err)
	}
	if _, _, err := tr.BorderSplit("a", Left); !errors.Is(err, ErrNoBorder) {
		t.Fatalf("a should have no left border: %v", err)
	}
	if _, _, err := tr.BorderSplit("a", Up); !errors.Is(err, ErrNoBorder) {
		t.Fatalf("a should have no top border: %v", err)
	}
	// b has a left border (the root divider) and a bottom border (its own split).
	if id, grow, err := tr.BorderSplit("b", Left); err != nil || id != root || grow {
		t.Fatalf("BorderSplit(b, Left) = %q %v %v", id, grow, err)
	}
	if id, _, err := tr.BorderSplit("b", Down); err != nil || id == root {
		t.Fatalf("BorderSplit(b, Down) = %q %v", id, err)
	}

	// Dragging b's left border outward by 5 grows b and shrinks a.
	applied, err := tr.ResizeBorder("b", Left, 5, outer)
	if err != nil || applied != 5 {
		t.Fatalf("ResizeBorder = %d, %v; want 5, nil", applied, err)
	}
	g := tr.Geometry(outer)
	if g["a"].Width != 15 || g["b"].Width != 25 {
		t.Fatalf("a=%v b=%v, want a 15 wide and b 25 wide", g["a"], g["b"])
	}
	// Inward is the mirror image.
	if applied, err = tr.ResizeBorder("b", Left, -5, outer); err != nil || applied != -5 {
		t.Fatalf("ResizeBorder inward = %d, %v", applied, err)
	}
	if w := tr.Geometry(outer)["a"].Width; w != 20 {
		t.Fatalf("a width = %d, want 20 after the mirror drag", w)
	}
	assertCovers(t, tr, outer)

	if _, err := tr.ResizeBorder("a", Dir(9), 1, outer); !errors.Is(err, ErrDir) {
		t.Fatalf("bad direction: %v", err)
	}
	if _, err := tr.ResizeBorder("nope", Right, 1, outer); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing leaf: %v", err)
	}
}

// ---------------------------------------------------------------- zoom

func TestZoomAndUnzoomRestoreExactGeometry(t *testing.T) {
	c := Constraints{MinWidth: 4, MinHeight: 1, Gap: 1}
	outer := rect(3, 2, 61, 21)
	tr := mustTree(t, "a", c)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "b", Rows, "cc")
	if _, err := tr.ResizeSplit(tr.Root(), 7, outer); err != nil {
		t.Fatal(err)
	}

	before := tr.Geometry(outer)
	if err := tr.Zoom("cc"); err != nil {
		t.Fatalf("zoom: %v", err)
	}
	if id, ok := tr.Zoomed(); !ok || id != "cc" {
		t.Fatalf("Zoomed = %q %v", id, ok)
	}
	zoomed := tr.Geometry(outer)
	if len(zoomed) != 1 || zoomed["cc"] != outer {
		t.Fatalf("zoomed geometry = %v, want only cc at %v", zoomed, outer)
	}
	if tr.Focus() != "cc" {
		t.Fatalf("zoom did not focus the pane: %q", tr.Focus())
	}
	// The tiling is still there underneath, untouched.
	for id, r := range before {
		if got := tr.TiledGeometry(outer)[id]; got != r {
			t.Fatalf("zoom disturbed the tiling for %q: %v -> %v", id, r, got)
		}
	}

	tr.Unzoom()
	after := tr.Geometry(outer)
	if len(after) != len(before) {
		t.Fatalf("after unzoom: %d leaves, want %d", len(after), len(before))
	}
	for id, r := range before {
		if after[id] != r {
			t.Fatalf("unzoom did not restore %q: %v -> %v", id, r, after[id])
		}
	}
}

func TestToggleZoom(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b") // focus is b
	if err := tr.ToggleZoom(); err != nil {
		t.Fatal(err)
	}
	if id, ok := tr.Zoomed(); !ok || id != "b" {
		t.Fatalf("Zoomed = %q %v", id, ok)
	}
	if err := tr.ToggleZoom(); err != nil {
		t.Fatal(err)
	}
	if _, ok := tr.Zoomed(); ok {
		t.Fatal("toggle did not unzoom")
	}
	// Toggling while a DIFFERENT pane is zoomed moves the zoom.
	if err := tr.Zoom("a"); err != nil {
		t.Fatal(err)
	}
	if err := tr.SetFocus("b"); err != nil {
		t.Fatal(err)
	}
	if err := tr.ToggleZoom(); err != nil {
		t.Fatal(err)
	}
	if id, _ := tr.Zoomed(); id != "b" {
		t.Fatalf("zoom = %q, want b", id)
	}

	empty := NewEmpty(flat)
	if err := empty.ToggleZoom(); !errors.Is(err, ErrEmpty) {
		t.Fatalf("empty toggle: %v", err)
	}
	if _, err := empty.FocusDir(Left, rect(0, 0, 10, 10)); !errors.Is(err, ErrEmpty) {
		t.Fatalf("empty focus move: %v", err)
	}
}

func TestZoomErrors(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	if err := tr.Zoom("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if err := tr.Zoom(tr.Root()); !errors.Is(err, ErrNotLeaf) {
		t.Fatalf("err = %v", err)
	}
}

// ---------------------------------------------------------------- focus

func TestFocusDir(t *testing.T) {
	//  +------+------+
	//  |  a   |  b   |
	//  +------+------+
	//  |  cc  |  d   |
	//  +------+------+
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "a", Rows, "cc")
	mustSplit(t, tr, "b", Rows, "d")
	outer := rect(0, 0, 80, 24)

	steps := []struct {
		from ID
		d    Dir
		want ID
	}{
		{"a", Right, "b"},
		{"a", Down, "cc"},
		{"a", Left, "a"}, // nothing to the left: focus stays
		{"a", Up, "a"},
		{"b", Left, "a"},
		{"b", Down, "d"},
		{"d", Up, "b"},
		{"d", Left, "cc"},
		{"cc", Right, "d"},
		{"cc", Up, "a"},
	}
	for _, s := range steps {
		if err := tr.SetFocus(s.from); err != nil {
			t.Fatal(err)
		}
		got, err := tr.FocusDir(s.d, outer)
		if err != nil {
			t.Fatalf("FocusDir: %v", err)
		}
		if got != s.want {
			t.Errorf("from %q going %v: got %q, want %q", s.from, s.d, got, s.want)
		}
		if tr.Focus() != got {
			t.Errorf("FocusDir returned %q but Focus() is %q", got, tr.Focus())
		}
	}

	if _, err := tr.FocusDir(Dir(0), outer); !errors.Is(err, ErrDir) {
		t.Fatalf("bad dir: %v", err)
	}
	// A zoomed layout has one visible pane, so directional movement is a no-op.
	if err := tr.Zoom("a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := tr.FocusDir(Right, outer); got != "a" {
		t.Fatalf("zoomed FocusDir = %q, want a", got)
	}
}

func TestFocusNextPrevWraps(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	mustSplit(t, tr, "b", Columns, "cc")
	if err := tr.SetFocus("a"); err != nil {
		t.Fatal(err)
	}
	want := []ID{"b", "cc", "a", "b"}
	for i, w := range want {
		if got := tr.FocusNext(); got != w {
			t.Fatalf("step %d: next = %q, want %q", i, got, w)
		}
	}
	if got := tr.FocusPrev(); got != "a" {
		t.Fatalf("prev = %q, want a", got)
	}
	if got := tr.FocusPrev(); got != "cc" {
		t.Fatalf("prev wrap = %q, want cc", got)
	}
	if got := NewEmpty(flat).FocusNext(); got != "" {
		t.Fatalf("empty next = %q", got)
	}
}

func TestSetFocusErrors(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	if err := tr.SetFocus("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if err := tr.SetFocus(tr.Root()); !errors.Is(err, ErrNotLeaf) {
		t.Fatalf("err = %v", err)
	}
}

func TestRectAndInfo(t *testing.T) {
	tr := mustTree(t, "a", flat)
	mustSplit(t, tr, "a", Columns, "b")
	outer := rect(0, 0, 10, 4)

	r, err := tr.Rect("a", outer)
	if err != nil || r != rect(0, 0, 5, 4) {
		t.Fatalf("Rect(a) = %v, %v", r, err)
	}
	if _, err := tr.Rect("nope", outer); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if _, err := tr.Rect(tr.Root(), outer); !errors.Is(err, ErrNotLeaf) {
		t.Fatalf("err = %v", err)
	}
	// A pane hidden behind a zoom has no rectangle, and that is not an error.
	if err := tr.Zoom("b"); err != nil {
		t.Fatal(err)
	}
	if r, err = tr.Rect("a", outer); err != nil || !r.Empty() {
		t.Fatalf("hidden Rect = %v, %v; want empty, nil", r, err)
	}

	in := mustInfo(t, tr, tr.Root())
	if in.Leaf || in.Orient != Columns || in.A != "a" || in.B != "b" || in.Parent != "" {
		t.Fatalf("root info = %+v", in)
	}
	if leaf := mustInfo(t, tr, "a"); !leaf.Leaf || leaf.Orient != 0 || leaf.Parent != tr.Root() {
		t.Fatalf("leaf info = %+v", leaf)
	}
	if _, err := tr.Info("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestStringersAndOrientHelpers(t *testing.T) {
	if Columns.String() != "columns" || Rows.String() != "rows" || Orient(7).String() == "" {
		t.Fatal("Orient.String")
	}
	if Columns.Other() != Rows || Rows.Other() != Columns {
		t.Fatal("Orient.Other")
	}
	if !Columns.Valid() || Orient(0).Valid() {
		t.Fatal("Orient.Valid")
	}
	if Left.String() != "left" || Right.String() != "right" || Up.String() != "up" || Down.String() != "down" {
		t.Fatal("Dir.String")
	}
	if Dir(9).String() == "" || Dir(0).Valid() || !Down.Valid() {
		t.Fatal("Dir.Valid")
	}
	if Left.Orient() != Columns || Down.Orient() != Rows {
		t.Fatal("Dir.Orient")
	}
}

func TestAddSeedsAndSplitsFocus(t *testing.T) {
	tr := NewEmpty(flat)
	if err := tr.Add("a", Columns); err != nil {
		t.Fatal(err)
	}
	if err := tr.Add("b", Rows); err != nil {
		t.Fatal(err)
	}
	if err := tr.Add("cc", Columns); err != nil {
		t.Fatal(err)
	}
	if got := tr.Leaves(); len(got) != 3 {
		t.Fatalf("leaves = %v", got)
	}
	if tr.Focus() != "cc" {
		t.Fatalf("focus = %q", tr.Focus())
	}
	// Add recovers when focus has gone stale.
	tr.focus = "ghost"
	if err := tr.Add("d", Rows); err != nil {
		t.Fatalf("Add with stale focus: %v", err)
	}
	if tr.Len() != 4 {
		t.Fatalf("len = %d", tr.Len())
	}
	if err := tr.Add("", Columns); !errors.Is(err, ErrID) {
		t.Fatalf("empty id: %v", err)
	}
	if _, err := New("", flat); !errors.Is(err, ErrID) {
		t.Fatalf("New(\"\") = %v", err)
	}
}

func TestConstraintsNormalized(t *testing.T) {
	tr := NewEmpty(Constraints{MinWidth: 0, MinHeight: -3, Gap: -1})
	if got := tr.Constraints(); got != (Constraints{MinWidth: 1, MinHeight: 1, Gap: 0}) {
		t.Fatalf("normalized = %+v", got)
	}
	if w, h := NewEmpty(flat).MinSize(); w != 0 || h != 0 {
		t.Fatalf("empty MinSize = %dx%d", w, h)
	}
	var zero pane.Region
	if !zero.Empty() {
		t.Fatal("pane.Region zero value should be empty")
	}
}
