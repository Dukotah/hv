package layout

import (
	"reflect"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

func sampleDoc() *NodeDoc {
	return &NodeDoc{ID: "@1", Orient: Columns, Ratio: 0.3,
		A: &NodeDoc{ID: "a"},
		B: &NodeDoc{ID: "@2", Orient: Rows, Ratio: 0.7,
			A: &NodeDoc{ID: "b"},
			B: &NodeDoc{ID: "@3", Orient: Columns, Ratio: 0.6, A: &NodeDoc{ID: "c"}, B: &NodeDoc{ID: "d"}},
		},
	}
}

func TestNodeDocLeavesMatchTheTree(t *testing.T) {
	d := sampleDoc()
	s, err := FromDoc(Document{Version: Version, Workspaces: []WorkspaceDoc{{Name: "w", Root: d}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := d.Leaves(), s.Active().Tree.Leaves(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Leaves = %v, tree says %v", got, want)
	}
	if (*NodeDoc)(nil).Leaves() != nil {
		t.Fatal("a nil tree has leaves")
	}
}

func TestNodeDocPrune(t *testing.T) {
	d := sampleDoc()
	got := d.Prune(func(id ID) bool { return id != "b" })
	want := &NodeDoc{ID: "@1", Orient: Columns, Ratio: 0.3,
		A: &NodeDoc{ID: "a"},
		B: &NodeDoc{ID: "@3", Orient: Columns, Ratio: 0.6, A: &NodeDoc{ID: "c"}, B: &NodeDoc{ID: "d"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Prune(b) = %+v", got)
	}
	if !reflect.DeepEqual(d, sampleDoc()) {
		t.Fatal("Prune changed its receiver")
	}
	if got := d.Prune(func(ID) bool { return false }); got != nil {
		t.Fatalf("pruning every leaf left %+v", got)
	}
	if got := d.Prune(func(id ID) bool { return id == "c" }); !reflect.DeepEqual(got, &NodeDoc{ID: "c"}) {
		t.Fatalf("one leaf left: %+v", got)
	}
}

// TestNodeDocSizeInvertsGeometry: the container worked back from the leaves'
// rectangles is the container they were laid out in.
func TestNodeDocSizeInvertsGeometry(t *testing.T) {
	for _, gap := range []int{0, 1} {
		c := DefaultConstraints
		c.Gap = gap
		s, err := FromDoc(Document{Version: Version, Constraints: c, Workspaces: []WorkspaceDoc{{Name: "w", Root: sampleDoc()}}})
		if err != nil {
			t.Fatal(err)
		}
		rects := s.Active().Tree.Geometry(pane.Region{Width: 137, Height: 41})
		w, h, ok := sampleDoc().Size(func(id ID) (int, int, bool) {
			r, ok := rects[id]
			return r.Width, r.Height, ok
		}, gap)
		if !ok || w != 137 || h != 41 {
			t.Fatalf("gap %d: Size = %dx%d (%v), want 137x41", gap, w, h, ok)
		}
	}
	if _, _, ok := sampleDoc().Size(func(id ID) (int, int, bool) { return 10, 10, id != "c" }, 0); ok {
		t.Fatal("a size with an unknown leaf")
	}
}
