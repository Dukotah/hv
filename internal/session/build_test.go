package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
)

// nested is a session someone built by hand: a pane on the left with a dragged
// divider, and on the right a stack whose lower half is split again.
//
//	+---+--------+
//	|   |   b    |
//	| a +---+----+
//	|   | c | d  |
//	+---+---+----+
func nested() layout.WorkspaceDoc {
	return layout.WorkspaceDoc{
		Focus: "c",
		Root: &layout.NodeDoc{ID: "@1", Orient: layout.Columns, Ratio: 0.3,
			A: &layout.NodeDoc{ID: "a"},
			B: &layout.NodeDoc{ID: "@2", Orient: layout.Rows, Ratio: 0.7,
				A: &layout.NodeDoc{ID: "b"},
				B: &layout.NodeDoc{ID: "@3", Orient: layout.Columns, Ratio: 0.6,
					A: &layout.NodeDoc{ID: "c"},
					B: &layout.NodeDoc{ID: "d"},
				},
			},
		},
	}
}

// shape renders a tree with its leaves renamed by name and its split ids left
// out, which differ between any two trees built separately.
func shape(n *layout.NodeDoc, name func(layout.ID) string) string {
	if n == nil {
		return "nil"
	}
	if n.A == nil && n.B == nil {
		return name(n.ID)
	}
	o := "C"
	if n.Orient == layout.Rows {
		o = "R"
	}
	return fmt.Sprintf("%s%.2f(%s,%s)", o, n.Ratio, shape(n.A, name), shape(n.B, name))
}

func same(id layout.ID) string { return string(id) }

// leafPlan starts leaf x as `agent x` in /x.
func leafPlan(_ context.Context, leaf layout.ID) (LeafStart, error) {
	return LeafStart{Pane: PaneSpec{Command: []string{"agent", string(leaf)}, Dir: "/" + string(leaf)}}, nil
}

// liveShape is the session's tree as the Manager has it, leaves named by the
// description's leaf each pane was built from.
func liveShape(t *testing.T, m Manager, b Built) (string, Info) {
	t.Helper()
	in, err := m.Get(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	var wd layout.WorkspaceDoc
	if err := json.Unmarshal(in.Layout, &wd); err != nil {
		t.Fatal(err)
	}
	names := map[PaneID]string{}
	for _, l := range b.Leaves {
		if l.Started() {
			names[l.Pane] = string(l.Leaf)
		}
	}
	return shape(wd.Root, func(id layout.ID) string {
		if n, ok := names[id]; ok {
			return n
		}
		return "?" + string(id)
	}), in
}

func TestBuildMakesTheSameTreeRatiosIncluded(t *testing.T) {
	m, _ := newFakeMux(t)
	spec := BuildSpec{Name: "alpha", Cols: 120, Rows: 40, Tree: nested()}
	b, err := Build(context.Background(), m, spec, leafPlan, 0)
	if err != nil {
		t.Fatal(err)
	}
	if b.Layout != nil {
		t.Fatalf("layout: %v", b.Layout)
	}
	got, in := liveShape(t, m, b)
	if want := shape(spec.Tree.Root, same); got != want {
		t.Fatalf("built %s, want %s", got, want)
	}
	if in.Name != "alpha" {
		t.Fatalf("name %q", in.Name)
	}
	byLeaf := map[layout.ID]LeafResult{}
	for _, l := range b.Leaves {
		byLeaf[l.Leaf] = l
	}
	if in.Focused != byLeaf["c"].Pane {
		t.Fatalf("focus is on %s, want c's pane %s", in.Focused, byLeaf["c"].Pane)
	}
	for _, p := range in.Panes {
		for leaf, l := range byLeaf {
			if l.Pane == p.ID && (p.Dir != "/"+string(leaf) || !slices.Equal(p.Command, []string{"agent", string(leaf)})) {
				t.Errorf("pane for %s runs %v in %s", leaf, p.Command, p.Dir)
			}
		}
	}
	// The session is the size it was asked for: the panes tile 120x40.
	sizes := map[layout.ID][2]int{}
	for _, p := range in.Panes {
		sizes[p.ID] = [2]int{p.Cols, p.Rows}
	}
	var wd layout.WorkspaceDoc
	_ = json.Unmarshal(in.Layout, &wd)
	c, r, ok := wd.Root.Size(func(id layout.ID) (int, int, bool) { s, ok := sizes[id]; return s[0], s[1], ok }, layout.DefaultConstraints.Gap)
	if !ok || c != 120 || r != 40 {
		t.Fatalf("panes tile %dx%d (ok=%v), want 120x40", c, r, ok)
	}
}

func TestBuildRestoresZoom(t *testing.T) {
	m, _ := newFakeMux(t)
	tree := nested()
	tree.Zoom = "b"
	b, err := Build(context.Background(), m, BuildSpec{Name: "z", Cols: 100, Rows: 30, Tree: tree}, leafPlan, 0)
	if err != nil || b.Layout != nil {
		t.Fatalf("err=%v layout=%v", err, b.Layout)
	}
	in, _ := m.Get(context.Background(), b.ID)
	if want := b.Leaves[1].Pane; in.Zoomed != want {
		t.Fatalf("zoomed %q, want b's pane %q", in.Zoomed, want)
	}
}

// TestBuildLosesOnlyThePaneThatFails is #68's other half: a pane that will
// not start is reported by name, and the others come back where they were,
// its sibling taking its space.
func TestBuildLosesOnlyThePaneThatFails(t *testing.T) {
	for _, c := range []struct {
		fail string
		want string
	}{
		{"b", "C0.30(a,C0.60(c,d))"},
		{"a", "R0.70(b,C0.60(c,d))"}, // the first pane: the session starts from b
		{"c", "C0.30(a,R0.70(b,d))"},
		{"d", "C0.30(a,R0.70(b,c))"},
	} {
		t.Run(c.fail, func(t *testing.T) {
			boom := errors.New("no such program")
			m, _ := newFakeMux(t, func(o *Options) {
				start := o.Start
				o.Start = func(cfg pane.Config) (Runner, error) {
					if cfg.Dir == "/"+c.fail {
						return nil, boom
					}
					return start(cfg)
				}
			})
			b, err := Build(context.Background(), m, BuildSpec{Name: "s", Cols: 120, Rows: 40, Tree: nested()}, leafPlan, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range b.Leaves {
				failed := string(l.Leaf) == c.fail
				if failed != !l.Started() {
					t.Errorf("leaf %s started=%v", l.Leaf, l.Started())
				}
				if failed && !errors.Is(l.Err, boom) {
					t.Errorf("leaf %s: err %v, want the start error", l.Leaf, l.Err)
				}
			}
			if got, _ := liveShape(t, m, b); got != c.want {
				t.Fatalf("built %s, want %s", got, c.want)
			}
			if b.Layout != nil {
				t.Fatalf("layout: %v", b.Layout)
			}
		})
	}
}

func TestBuildRecordsASkipAsANoticeNotAFailure(t *testing.T) {
	m, _ := newFakeMux(t)
	plan := func(ctx context.Context, leaf layout.ID) (LeafStart, error) {
		if leaf == "d" {
			return LeafStart{}, fmt.Errorf("%w: d is running in the background", ErrSkipped)
		}
		return leafPlan(ctx, leaf)
	}
	b, err := Build(context.Background(), m, BuildSpec{Name: "s", Tree: nested()}, plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	d := b.Leaves[3]
	if d.Started() || d.Err != nil || !strings.Contains(d.Notice, "background") {
		t.Fatalf("d = %+v", d)
	}
}

func TestBuildWithNothingToStartMakesNoSession(t *testing.T) {
	m, _ := newFakeMux(t, func(o *Options) {
		o.Start = func(pane.Config) (Runner, error) { return nil, errors.New("nope") }
	})
	b, err := Build(context.Background(), m, BuildSpec{Name: "s", Tree: nested()}, leafPlan, 0)
	if err == nil || b.ID != "" {
		t.Fatalf("err=%v id=%q", err, b.ID)
	}
	if list, _ := m.List(context.Background()); len(list) != 0 {
		t.Fatalf("sessions left behind: %+v", list)
	}
	for _, l := range b.Leaves {
		if l.Err == nil {
			t.Errorf("leaf %s has no error", l.Leaf)
		}
	}
}

// TestBuildFallsBackInPlace: a pane whose continue exits at once is replaced
// by its fresh start in the same place in the tree, the first pane as well as
// a split one.
func TestBuildFallsBackInPlace(t *testing.T) {
	m, fs := newFakeMux(t, func(o *Options) {
		start := o.Start
		o.Start = func(cfg pane.Config) (Runner, error) {
			r, err := start(cfg)
			if err == nil && slices.Contains(cfg.Args, "--continue") {
				r.(*fakeRunner).exit(errors.New("no conversation"))
			}
			return r, err
		}
	})
	plan := func(_ context.Context, leaf layout.ID) (LeafStart, error) {
		ls := LeafStart{Pane: PaneSpec{Command: []string{"agent", string(leaf)}, Dir: "/" + string(leaf)}}
		if leaf == "a" || leaf == "c" {
			ls.Fallback = ls.Pane.Command
			ls.Pane.Command = []string{"agent", string(leaf), "--continue"}
		}
		return ls, nil
	}
	b, err := Build(context.Background(), m, BuildSpec{Name: "s", Cols: 120, Rows: 40, Tree: nested()}, plan, 3*time.Second) // ends as soon as the exit is seen
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range b.Leaves {
		if want := []string{"agent", string(l.Leaf)}; !l.Started() || !reflect.DeepEqual(l.Command, want) {
			t.Errorf("leaf %s: started=%v command %v, want %v", l.Leaf, l.Started(), l.Command, want)
		}
	}
	if got, _ := liveShape(t, m, b); got != shape(nested().Root, same) {
		t.Fatalf("built %s", got)
	}
	if fs.len() != 6 {
		t.Fatalf("%d panes were started, want 4 and 2 fallbacks", fs.len())
	}
}

// noRatios is a Manager that cannot move a divider.
type noRatios struct{ Manager }

func TestBuildSaysWhenRatiosCouldNotBeSet(t *testing.T) {
	m, _ := newFakeMux(t)
	b, err := Build(context.Background(), noRatios{m}, BuildSpec{Name: "s", Tree: nested()}, leafPlan, 0)
	if err != nil {
		t.Fatal(err)
	}
	if b.Layout == nil || !strings.Contains(b.Layout.Error(), "ratios were not restored") {
		t.Fatalf("layout error %v", b.Layout)
	}
	for _, l := range b.Leaves {
		if !l.Started() {
			t.Errorf("leaf %s not started", l.Leaf)
		}
	}
}
