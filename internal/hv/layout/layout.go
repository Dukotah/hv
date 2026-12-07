// Package layout computes pane geometry. It is the Phase 2c lane of the hv
// roadmap and it is deliberately the most boring package in hv: a BSP tree, an
// integer rectangle assignment pass, and nothing else.
//
// The isolation is the point. layout does no I/O, owns no panes, spawns no
// goroutines and imports neither the daemon nor the UI. It borrows exactly one
// type from a sibling — [pane.Region], the integer cell rectangle that the
// render path already speaks — so that a rectangle computed here needs no
// translation to be painted. Everything layout knows about a pane is its
// [ID]; it never holds a backend, a PTY or a session.
//
// That buys exhaustive table and property testing: every behaviour in here is a
// pure function of (tree, container size), so a failing layout is reproducible
// from two values and never from a race.
//
// # Model
//
//	Set         — several independent Workspaces, exactly one active.
//	Workspace   — one tiling Tree plus a stack of floating panes.
//	Tree        — a binary space partition. Leaves are panes; splits are borders.
//
// A split is either [Columns] (children side by side, the divider is vertical)
// or [Rows] (children stacked, the divider is horizontal). The names describe
// the children, not the divider, because "horizontal split" means opposite
// things in tmux and in i3 and this package refuses to pick a side.
//
// # The exactness contract
//
// For any tree and any container rectangle, [Tree.Geometry] tiles the container
// EXACTLY: no leaf escapes the container, no two leaves overlap, and every cell
// of the container is either inside exactly one leaf or inside a divider gap.
// This holds for degenerate containers too — a container narrower than the
// minimum pane size, or narrower than a single divider, produces zero-width
// leaves rather than a gap, an overlap or an error. Callers that want to refuse
// to render instead can ask [Tree.Fits] first.
//
// Exactness is structural, not arithmetic: each split hands its first child a
// rounded size and its second child the literal remainder, so there is no
// accumulated rounding error to go looking for.
package layout

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/Dukotah/hv/internal/hv/pane"
)

// ID addresses a node in a tree. For a leaf it is the pane id the daemon uses
// (daemon.PaneCreateResponse.ID, a string), so a rectangle out of this package
// is addressed the same way as the pane it belongs to. Split ids are generated
// by the tree and are stable across serialisation.
type ID string

// Orient is the direction a split lays its two children out in.
type Orient uint8

// Split orientations. The zero value is invalid, so a forgotten orientation is
// an error instead of silently meaning "columns".
const (
	// Columns places the children side by side; the divider is vertical.
	Columns Orient = iota + 1
	// Rows stacks the children; the divider is horizontal.
	Rows
)

// String implements fmt.Stringer.
func (o Orient) String() string {
	switch o {
	case Columns:
		return "columns"
	case Rows:
		return "rows"
	default:
		return fmt.Sprintf("Orient(%d)", uint8(o))
	}
}

// Valid reports whether o is a known orientation.
func (o Orient) Valid() bool { return o == Columns || o == Rows }

// Other returns the perpendicular orientation.
func (o Orient) Other() Orient {
	if o == Columns {
		return Rows
	}
	return Columns
}

// Dir is a direction on the grid, used for directional focus movement and for
// naming which border of a pane to drag.
type Dir uint8

// Directions.
const (
	Left Dir = iota + 1
	Right
	Up
	Down
)

// String implements fmt.Stringer.
func (d Dir) String() string {
	switch d {
	case Left:
		return "left"
	case Right:
		return "right"
	case Up:
		return "up"
	case Down:
		return "down"
	default:
		return fmt.Sprintf("Dir(%d)", uint8(d))
	}
}

// Orient returns the split orientation a move in direction d travels along:
// Left/Right cross a [Columns] divider, Up/Down a [Rows] divider.
func (d Dir) Orient() Orient {
	if d == Left || d == Right {
		return Columns
	}
	return Rows
}

// Valid reports whether d is a known direction.
func (d Dir) Valid() bool { return d >= Left && d <= Down }

// Constraints are the sizing rules a tree is laid out under. They are fixed for
// the life of a tree (and of the [Set] that holds it) so that geometry stays a
// pure function of tree plus container.
type Constraints struct {
	// MinWidth and MinHeight are the smallest a leaf may be made by a split
	// ratio or a border drag, in cells. They are honoured whenever the
	// container is big enough to honour them; see [Tree.Fits].
	MinWidth  int `json:"minWidth"`
	MinHeight int `json:"minHeight"`
	// Gap is the cells consumed by the divider between a split's two children:
	// 0 for a borderless layout, 1 when the UI draws a single-cell rule.
	Gap int `json:"gap"`
}

// DefaultConstraints is what the console uses: a usable minimum pane, and no
// divider gap because lipgloss borders are drawn inside the pane rectangle.
var DefaultConstraints = Constraints{MinWidth: 10, MinHeight: 3, Gap: 0}

func (c Constraints) normalized() Constraints {
	if c.MinWidth < 1 {
		c.MinWidth = 1
	}
	if c.MinHeight < 1 {
		c.MinHeight = 1
	}
	if c.Gap < 0 {
		c.Gap = 0
	}
	return c
}

// Errors reported by this package. Every one of them is a programming error or
// a user action that cannot be honoured; none of them leaves a tree in a
// partially mutated state. Mutators validate first and write after.
var (
	// ErrNotFound means no node in the tree has that id.
	ErrNotFound = errors.New("layout: no such node")
	// ErrExists means the id is already in use.
	ErrExists = errors.New("layout: id already in use")
	// ErrNotLeaf means the id addresses a split where a leaf was required.
	ErrNotLeaf = errors.New("layout: node is not a leaf")
	// ErrNotSplit means the id addresses a leaf where a split was required.
	ErrNotSplit = errors.New("layout: node is not a split")
	// ErrEmpty means the tree has no panes at all.
	ErrEmpty = errors.New("layout: tree is empty")
	// ErrOrient means the orientation is not Columns or Rows.
	ErrOrient = errors.New("layout: invalid orientation")
	// ErrDir means the direction is not Left, Right, Up or Down.
	ErrDir = errors.New("layout: invalid direction")
	// ErrNoRoom means a resize could not move the border at all: both sides are
	// already at their minimum. Nothing was applied.
	ErrNoRoom = errors.New("layout: no room to resize")
	// ErrNoBorder means the pane has no border on that side to drag — it is
	// flush with the container edge.
	ErrNoBorder = errors.New("layout: pane has no border on that side")
	// ErrID means the id is empty or reserved.
	ErrID = errors.New("layout: invalid id")
)

// node is one vertex of the BSP tree: a leaf (a pane) or a split (two children
// and a ratio). Kept unexported so that the only way to mutate a tree is
// through a method that maintains the index, the parent links and the
// invariants together.
type node struct {
	id     ID
	orient Orient  // zero for a leaf
	ratio  float64 // split only: fraction of the available span given to a
	parent *node
	a, b   *node
}

func (n *node) isLeaf() bool { return n.a == nil }

// Info is a read-only view of one node, for a UI that wants to draw dividers or
// walk the structure without being handed mutable internals.
type Info struct {
	ID     ID
	Parent ID
	Leaf   bool
	Orient Orient  // zero for a leaf
	Ratio  float64 // split only
	A, B   ID      // split only
}

// Tree is one BSP tiling tree. It is not safe for concurrent use; the daemon
// owns one per workspace and mutates it from the session's own goroutine.
type Tree struct {
	c     Constraints
	root  *node
	index map[ID]*node
	seq   int
	zoom  ID // "" when not zoomed
	focus ID
}

// New returns a tree holding one leaf.
func New(first ID, c Constraints) (*Tree, error) {
	t := NewEmpty(c)
	if err := t.insertFirst(first); err != nil {
		return nil, err
	}
	return t, nil
}

// NewEmpty returns a tree with no panes. [Tree.Split] on an empty tree is
// invalid; use [Tree.Add] to seed it.
func NewEmpty(c Constraints) *Tree {
	return &Tree{c: c.normalized(), index: map[ID]*node{}}
}

// Constraints returns the sizing rules this tree was built with.
func (t *Tree) Constraints() Constraints { return t.c }

// Len returns the number of leaves (panes).
func (t *Tree) Len() int { return len(t.leaves()) }

// Empty reports whether the tree holds no panes.
func (t *Tree) Empty() bool { return t.root == nil }

func (t *Tree) insertFirst(id ID) error {
	if id == "" {
		return fmt.Errorf("%w: empty", ErrID)
	}
	if t.root != nil {
		return fmt.Errorf("layout: tree is not empty")
	}
	n := &node{id: id}
	t.root, t.index[id], t.focus = n, n, id
	return nil
}

// Add seeds an empty tree with its first pane. On a non-empty tree it splits
// the focused leaf, which is what a UI's "new pane" command wants.
func (t *Tree) Add(id ID, o Orient) error {
	if t.root == nil {
		return t.insertFirst(id)
	}
	target := t.focus
	if _, ok := t.index[target]; !ok {
		ls := t.leaves()
		target = ls[len(ls)-1].id
	}
	return t.Split(target, o, id)
}

// Split replaces the leaf target with a split whose children are target and a
// new leaf id, each taking half the space. The new leaf is placed after target
// (to its right for [Columns], below it for [Rows]) and takes focus.
func (t *Tree) Split(target ID, o Orient, id ID) error {
	return t.SplitRatio(target, o, id, false, 0.5)
}

// SplitRatio is Split with control over placement and division. ratio is the
// fraction of the span given to the FIRST child, and is clamped to (0,1).
// before places the new leaf first (left of, or above, target).
//
// Either the whole split happens or nothing does: the id and the orientation
// are validated before the tree is touched.
func (t *Tree) SplitRatio(target ID, o Orient, id ID, before bool, ratio float64) error {
	if !o.Valid() {
		return fmt.Errorf("%w: %d", ErrOrient, uint8(o))
	}
	if id == "" {
		return fmt.Errorf("%w: empty", ErrID)
	}
	if _, dup := t.index[id]; dup {
		return fmt.Errorf("%w: %q", ErrExists, id)
	}
	n, ok := t.index[target]
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, target)
	}
	if !n.isLeaf() {
		return fmt.Errorf("%w: %q", ErrNotLeaf, target)
	}

	leaf := &node{id: id}
	split := &node{id: t.nextSplitID(), orient: o, ratio: clampRatio(ratio), parent: n.parent}
	if before {
		split.a, split.b = leaf, n
	} else {
		split.a, split.b = n, leaf
	}
	leaf.parent, n.parent = split, split

	switch {
	case split.parent == nil:
		t.root = split
	case split.parent.a == n:
		split.parent.a = split
	default:
		split.parent.b = split
	}

	t.index[id] = leaf
	t.index[split.id] = split
	t.focus = id
	// A zoomed pane that just got a sibling is no longer the only pane on
	// screen; zoom is per-leaf and survives, which matches tmux.
	return nil
}

func (t *Tree) nextSplitID() ID {
	for {
		t.seq++
		id := ID(fmt.Sprintf("@%d", t.seq))
		if _, taken := t.index[id]; !taken {
			return id
		}
	}
}

// Remove deletes a leaf. Its sibling subtree takes over the whole of the
// removed parent's rectangle, so no space is lost and no split is left with one
// child. Removing the last leaf empties the tree.
//
// Focus and zoom follow: a removed focused pane hands focus to the sibling
// subtree's first leaf, and a removed zoomed pane clears zoom.
func (t *Tree) Remove(id ID) error {
	n, ok := t.index[id]
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if !n.isLeaf() {
		return fmt.Errorf("%w: %q", ErrNotLeaf, id)
	}

	parent := n.parent
	if parent == nil {
		delete(t.index, id)
		t.root, t.focus = nil, ""
		if t.zoom == id {
			t.zoom = ""
		}
		return nil
	}

	sib := parent.a
	if sib == n {
		sib = parent.b
	}
	sib.parent = parent.parent
	switch {
	case sib.parent == nil:
		t.root = sib
	case sib.parent.a == parent:
		sib.parent.a = sib
	default:
		sib.parent.b = sib
	}

	delete(t.index, id)
	delete(t.index, parent.id)
	if t.zoom == id {
		t.zoom = ""
	}
	if t.focus == id {
		t.focus = firstLeaf(sib).id
	}
	return nil
}

func firstLeaf(n *node) *node {
	for !n.isLeaf() {
		n = n.a
	}
	return n
}

// Has reports whether the id addresses any node.
func (t *Tree) Has(id ID) bool { _, ok := t.index[id]; return ok }

// IsLeaf reports whether the id addresses a leaf.
func (t *Tree) IsLeaf(id ID) bool {
	n, ok := t.index[id]
	return ok && n.isLeaf()
}

// Root returns the root node's id, or "" for an empty tree.
func (t *Tree) Root() ID {
	if t.root == nil {
		return ""
	}
	return t.root.id
}

// Info returns a read-only view of one node.
func (t *Tree) Info(id ID) (Info, error) {
	n, ok := t.index[id]
	if !ok {
		return Info{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	in := Info{ID: n.id, Leaf: n.isLeaf()}
	if n.parent != nil {
		in.Parent = n.parent.id
	}
	if !n.isLeaf() {
		in.Orient, in.Ratio, in.A, in.B = n.orient, n.ratio, n.a.id, n.b.id
	}
	return in, nil
}

func (t *Tree) leaves() []*node {
	if t.root == nil {
		return nil
	}
	out := make([]*node, 0, 8)
	var walk func(*node)
	walk = func(n *node) {
		if n.isLeaf() {
			out = append(out, n)
			return
		}
		walk(n.a)
		walk(n.b)
	}
	walk(t.root)
	return out
}

// Leaves returns every pane id in stable depth-first order: left-to-right for
// [Columns], top-to-bottom for [Rows]. The order is the reading order of the
// screen, so a UI can cycle panes with it and get no surprises.
func (t *Tree) Leaves() []ID {
	ns := t.leaves()
	out := make([]ID, len(ns))
	for i, n := range ns {
		out[i] = n.id
	}
	return out
}

// Focus returns the focused pane id, or "" for an empty tree.
func (t *Tree) Focus() ID { return t.focus }

// SetFocus focuses a leaf.
func (t *Tree) SetFocus(id ID) error {
	if !t.IsLeaf(id) {
		if t.Has(id) {
			return fmt.Errorf("%w: %q", ErrNotLeaf, id)
		}
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	t.focus = id
	return nil
}

// ---------------------------------------------------------------- geometry

// minSpan is the smallest span a subtree can be squeezed into along o while
// every leaf under it still meets the constraint. It is what makes a border
// drag correct in a deep tree: dragging one divider must not shove a pane three
// levels down below its minimum.
func (t *Tree) minSpan(n *node, o Orient) int {
	return t.measure(n, make(mins, 8))[axis(o)]
}

// MinSize returns the smallest container the whole tree fits in while every
// pane meets the constraints, borders included.
func (t *Tree) MinSize() (w, h int) {
	if t.root == nil {
		return 0, 0
	}
	return t.minSpan(t.root, Columns), t.minSpan(t.root, Rows)
}

// Fits reports whether outer is big enough for every pane to meet the
// constraints. Geometry is still exact when it does not fit; panes just get
// squeezed, possibly to zero. A UI can use this to show "terminal too small"
// instead of rendering slivers.
func (t *Tree) Fits(outer pane.Region) bool {
	w, h := t.MinSize()
	return outer.Width >= w && outer.Height >= h
}

// mins is the memo table for one geometry pass: every node's minimum span in
// both orientations, computed bottom-up in a single walk. Without it the
// geometry pass asks each split to re-walk its own subtree and a deep tree
// degrades to quadratic; with it, a pass is linear in nodes.
type mins map[*node][2]int

// visitHook, when non-nil, is called once for every node a geometry pass
// actually computes: once per rectangle assigned, and once per minimum-span
// measurement that misses the memo table. It is the only instrumentation in
// this package and it exists for exactly one test — the one that asserts the
// pass is linear in nodes, so that a future "small" refactor cannot quietly
// reintroduce a per-split subtree re-walk and make a 500-pane layout quadratic.
// Nothing in hv sets it; it is nil in every build.
var visitHook func()

func visit() {
	if visitHook != nil {
		visitHook()
	}
}

func (t *Tree) measure(n *node, m mins) [2]int {
	if v, ok := m[n]; ok {
		return v
	}
	visit()
	var v [2]int
	if n.isLeaf() {
		v = [2]int{t.c.MinWidth, t.c.MinHeight}
	} else {
		a, b := t.measure(n.a, m), t.measure(n.b, m)
		for i, o := range [2]Orient{Columns, Rows} {
			if n.orient == o {
				v[i] = a[i] + t.c.Gap + b[i]
			} else {
				v[i] = maxInt(a[i], b[i])
			}
		}
	}
	m[n] = v
	return v
}

func axis(o Orient) int {
	if o == Columns {
		return 0
	}
	return 1
}

// splitSpans divides span between a split's two children, returning the first
// child's span, the divider's span, and the second child's span. The three
// always sum to span exactly — that is the whole exactness guarantee, in one
// function.
func (t *Tree) splitSpans(n *node, span int, m mins) (first, gap, second int) {
	gap = t.c.Gap
	if gap > span {
		gap = span
	}
	if gap < 0 {
		gap = 0
	}
	avail := span - gap
	if avail < 0 {
		avail = 0
	}

	i := axis(n.orient)
	first = int(math.Round(n.ratio * float64(avail)))
	lo, hi := t.measure(n.a, m)[i], avail-t.measure(n.b, m)[i]
	if lo <= hi {
		// There is room for both minimums: honour them.
		first = clampInt(first, lo, hi)
	}
	first = clampInt(first, 0, avail)
	return first, gap, avail - first
}

func (t *Tree) assign(n *node, r pane.Region, out map[ID]pane.Region, m mins) {
	visit()
	out[n.id] = r
	if n.isLeaf() {
		return
	}
	if n.orient == Columns {
		first, gap, second := t.splitSpans(n, r.Width, m)
		t.assign(n.a, pane.Region{X: r.X, Y: r.Y, Width: first, Height: r.Height}, out, m)
		t.assign(n.b, pane.Region{X: r.X + first + gap, Y: r.Y, Width: second, Height: r.Height}, out, m)
		return
	}
	first, gap, second := t.splitSpans(n, r.Height, m)
	t.assign(n.a, pane.Region{X: r.X, Y: r.Y, Width: r.Width, Height: first}, out, m)
	t.assign(n.b, pane.Region{X: r.X, Y: r.Y + first + gap, Width: r.Width, Height: second}, out, m)
}

// Nodes assigns a rectangle to EVERY node, splits included, ignoring zoom. The
// UI wants this to draw dividers; most callers want [Tree.Geometry].
//
// Cost is one depth-first pass: O(nodes), with no repeated subtree walks —
// except the minimum-span lookups, which are memoised per pass.
func (t *Tree) Nodes(outer pane.Region) map[ID]pane.Region {
	out := make(map[ID]pane.Region, len(t.index))
	if t.root == nil {
		return out
	}
	m := make(mins, len(t.index))
	t.assign(t.root, outer, out, m)
	return out
}

// TiledGeometry assigns a rectangle to every leaf, ignoring zoom.
func (t *Tree) TiledGeometry(outer pane.Region) map[ID]pane.Region {
	all := t.Nodes(outer)
	out := make(map[ID]pane.Region, len(all))
	for _, n := range t.leaves() {
		out[n.id] = all[n.id]
	}
	return out
}

// Geometry assigns a rectangle to every VISIBLE leaf. When a pane is zoomed it
// is the only entry and it covers outer entirely; unzooming restores the exact
// prior rectangles because none of them were ever stored — geometry is derived,
// so there is nothing to lose.
func (t *Tree) Geometry(outer pane.Region) map[ID]pane.Region {
	if z, ok := t.Zoomed(); ok {
		return map[ID]pane.Region{z: outer}
	}
	return t.TiledGeometry(outer)
}

// Rect returns one leaf's visible rectangle.
func (t *Tree) Rect(id ID, outer pane.Region) (pane.Region, error) {
	if !t.IsLeaf(id) {
		if t.Has(id) {
			return pane.Region{}, fmt.Errorf("%w: %q", ErrNotLeaf, id)
		}
		return pane.Region{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	g := t.Geometry(outer)
	r, ok := g[id]
	if !ok {
		return pane.Region{}, nil // hidden behind a zoom
	}
	return r, nil
}

// ---------------------------------------------------------------- zoom

// Zoom makes one leaf occupy the whole container until [Tree.Unzoom].
func (t *Tree) Zoom(id ID) error {
	if !t.IsLeaf(id) {
		if t.Has(id) {
			return fmt.Errorf("%w: %q", ErrNotLeaf, id)
		}
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	t.zoom, t.focus = id, id
	return nil
}

// Unzoom restores tiling. It is a no-op when nothing is zoomed.
func (t *Tree) Unzoom() { t.zoom = "" }

// ToggleZoom zooms the focused pane, or unzooms if it is already zoomed.
func (t *Tree) ToggleZoom() error {
	if z, ok := t.Zoomed(); ok && z == t.focus {
		t.Unzoom()
		return nil
	}
	if t.focus == "" {
		return ErrEmpty
	}
	return t.Zoom(t.focus)
}

// Zoomed returns the zoomed pane id. A tree with one leaf is NOT reported as
// zoomed unless it was explicitly zoomed.
func (t *Tree) Zoomed() (ID, bool) {
	if t.zoom == "" {
		return "", false
	}
	if !t.IsLeaf(t.zoom) {
		t.zoom = "" // the pane went away under us
		return "", false
	}
	return t.zoom, true
}

// ---------------------------------------------------------------- resize

// SetRatio sets a split's division directly, clamped to (0,1). Minimums are
// enforced at geometry time, not here, so a ratio survives a container that is
// temporarily too small to honour it.
func (t *Tree) SetRatio(split ID, ratio float64) error {
	n, ok := t.index[split]
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, split)
	}
	if n.isLeaf() {
		return fmt.Errorf("%w: %q", ErrNotSplit, split)
	}
	n.ratio = clampRatio(ratio)
	return nil
}

// ResizeSplit moves a split's divider by delta cells within container outer:
// positive grows the first child, negative the second.
//
// The move is CLAMPED, never partial. If delta would push either side (or any
// pane nested inside either side) below its minimum, the divider stops at the
// limit and the applied delta is returned. If it cannot move at all, nothing is
// changed and the error is [ErrNoRoom].
func (t *Tree) ResizeSplit(split ID, delta int, outer pane.Region) (applied int, err error) {
	n, ok := t.index[split]
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrNotFound, split)
	}
	if n.isLeaf() {
		return 0, fmt.Errorf("%w: %q", ErrNotSplit, split)
	}

	rect := t.Nodes(outer)[split]
	span := rect.Width
	if n.orient == Rows {
		span = rect.Height
	}
	m := make(mins, len(t.index))
	cur, gap, _ := t.splitSpans(n, span, m)
	avail := span - gap
	if avail <= 0 {
		return 0, ErrNoRoom
	}
	i := axis(n.orient)
	lo, hi := t.measure(n.a, m)[i], avail-t.measure(n.b, m)[i]
	if lo > hi {
		return 0, ErrNoRoom
	}
	want := clampInt(cur+delta, lo, hi)
	if want == cur {
		if delta == 0 {
			return 0, nil
		}
		return 0, ErrNoRoom
	}
	n.ratio = clampRatio(float64(want) / float64(avail))
	return want - cur, nil
}

// ResizeSplitFraction moves a divider by a fraction of its own span (0.05 for
// "5% wider"), with the same clamping contract as [Tree.ResizeSplit]. Returns
// the delta actually applied, in cells.
func (t *Tree) ResizeSplitFraction(split ID, frac float64, outer pane.Region) (int, error) {
	n, ok := t.index[split]
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrNotFound, split)
	}
	if n.isLeaf() {
		return 0, fmt.Errorf("%w: %q", ErrNotSplit, split)
	}
	rect := t.Nodes(outer)[split]
	span := rect.Width
	if n.orient == Rows {
		span = rect.Height
	}
	_, gap, _ := t.splitSpans(n, span, make(mins, len(t.index)))
	cells := int(math.Round(frac * float64(span-gap)))
	if cells == 0 && frac != 0 {
		if frac > 0 {
			cells = 1
		} else {
			cells = -1
		}
	}
	return t.ResizeSplit(split, cells, outer)
}

// BorderSplit returns the split whose divider runs along the given side of a
// leaf — the one a mouse drag on that edge should move, and whether moving that
// divider in direction d means growing its first child.
func (t *Tree) BorderSplit(leaf ID, d Dir) (split ID, grow bool, err error) {
	if !d.Valid() {
		return "", false, fmt.Errorf("%w: %d", ErrDir, uint8(d))
	}
	n, ok := t.index[leaf]
	if !ok {
		return "", false, fmt.Errorf("%w: %q", ErrNotFound, leaf)
	}
	if !n.isLeaf() {
		return "", false, fmt.Errorf("%w: %q", ErrNotLeaf, leaf)
	}
	// A pane's right border is the nearest Columns ancestor it sits in the
	// FIRST child of; its left border, the nearest it sits in the second.
	wantFirst := d == Right || d == Down
	o := d.Orient()
	for cur := n; cur.parent != nil; cur = cur.parent {
		p := cur.parent
		if p.orient != o {
			continue
		}
		if (p.a == cur) == wantFirst {
			return p.id, wantFirst, nil
		}
	}
	return "", false, fmt.Errorf("%w: %q %s", ErrNoBorder, leaf, d)
}

// ResizeBorder drags the border on the given side of a leaf outward by delta
// cells (negative pulls it inward, shrinking the pane). Same clamping contract
// as [Tree.ResizeSplit]: the returned delta is what was applied.
func (t *Tree) ResizeBorder(leaf ID, d Dir, delta int, outer pane.Region) (int, error) {
	split, grow, err := t.BorderSplit(leaf, d)
	if err != nil {
		return 0, err
	}
	signed := delta
	if !grow {
		signed = -delta
	}
	applied, err := t.ResizeSplit(split, signed, outer)
	if err != nil {
		return 0, err
	}
	if !grow {
		applied = -applied
	}
	return applied, nil
}

// ---------------------------------------------------------------- focus moves

// FocusDir moves focus to the nearest visible pane in direction d and returns
// it. Nearest is measured from the focused pane's edge in that direction, with
// perpendicular overlap preferred over raw distance, which is the behaviour
// tmux's select-pane -L/-R/-U/-D has and the one users expect.
//
// A zoomed layout has only one visible pane, so the move is a no-op.
func (t *Tree) FocusDir(d Dir, outer pane.Region) (ID, error) {
	if !d.Valid() {
		return "", fmt.Errorf("%w: %d", ErrDir, uint8(d))
	}
	if t.root == nil {
		return "", ErrEmpty
	}
	g := t.Geometry(outer)
	from, ok := g[t.focus]
	if !ok || len(g) < 2 {
		return t.focus, nil
	}

	type cand struct {
		id  ID
		gap int // distance travelled in d
		off int // perpendicular miss, 0 when the rows/cols overlap
	}
	var best *cand
	ids := make([]ID, 0, len(g))
	for id := range g {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	for _, id := range ids {
		if id == t.focus {
			continue
		}
		r := g[id]
		var gap, off int
		switch d {
		case Left:
			gap = from.X - (r.X + r.Width)
			off = perpMiss(from.Y, from.Height, r.Y, r.Height)
		case Right:
			gap = r.X - (from.X + from.Width)
			off = perpMiss(from.Y, from.Height, r.Y, r.Height)
		case Up:
			gap = from.Y - (r.Y + r.Height)
			off = perpMiss(from.X, from.Width, r.X, r.Width)
		case Down:
			gap = r.Y - (from.Y + from.Height)
			off = perpMiss(from.X, from.Width, r.X, r.Width)
		}
		if gap < 0 {
			continue // not in that direction
		}
		c := cand{id: id, gap: gap, off: off}
		if best == nil || c.off < best.off || (c.off == best.off && c.gap < best.gap) {
			b := c
			best = &b
		}
	}
	if best == nil {
		return t.focus, nil
	}
	t.focus = best.id
	return t.focus, nil
}

// perpMiss is how far two spans fail to overlap: 0 when they do.
func perpMiss(aStart, aLen, bStart, bLen int) int {
	aEnd, bEnd := aStart+aLen, bStart+bLen
	if aStart < bEnd && bStart < aEnd {
		return 0
	}
	if aEnd <= bStart {
		return bStart - aEnd + 1
	}
	return aStart - bEnd + 1
}

// FocusNext moves focus to the next pane in reading order, wrapping.
func (t *Tree) FocusNext() ID { return t.focusStep(1) }

// FocusPrev moves focus to the previous pane in reading order, wrapping.
func (t *Tree) FocusPrev() ID { return t.focusStep(-1) }

func (t *Tree) focusStep(by int) ID {
	ls := t.Leaves()
	if len(ls) == 0 {
		return ""
	}
	at := 0
	for i, id := range ls {
		if id == t.focus {
			at = i
			break
		}
	}
	t.focus = ls[((at+by)%len(ls)+len(ls))%len(ls)]
	return t.focus
}

// ---------------------------------------------------------------- helpers

func clampRatio(r float64) float64 {
	if math.IsNaN(r) {
		return 0.5
	}
	const eps = 1e-6
	return clampFloat(r, eps, 1-eps)
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampInt(v, lo, hi int) int {
	if lo > hi {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
