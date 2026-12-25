package layout

// Helpers on a serialised tree. A [NodeDoc] is a plain value with no pointers
// into a live tree, which makes it the layout description something outside
// the daemon can keep: the roster records one per session so `hv restore` can
// rebuild it, and a file that describes a layout by hand would be one too.

// Leaves returns the tree's leaf ids in order: left to right, top to bottom,
// the order [Tree.Leaves] gives for the same tree. A nil tree has none.
func (d *NodeDoc) Leaves() []ID {
	var out []ID
	var walk func(*NodeDoc)
	walk = func(n *NodeDoc) {
		if n == nil {
			return
		}
		if n.A == nil && n.B == nil {
			out = append(out, n.ID)
			return
		}
		walk(n.A)
		walk(n.B)
	}
	walk(d)
	return out
}

// Prune returns a copy of the tree holding only the leaves keep accepts. A
// split that loses one child is replaced by the other, which then takes the
// split's whole space, as closing a pane does in a live tree. A tree that
// loses every leaf is nil. The receiver is not changed.
func (d *NodeDoc) Prune(keep func(ID) bool) *NodeDoc {
	if d == nil {
		return nil
	}
	if d.A == nil && d.B == nil {
		if !keep(d.ID) {
			return nil
		}
		return &NodeDoc{ID: d.ID}
	}
	a, b := d.A.Prune(keep), d.B.Prune(keep)
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return &NodeDoc{ID: d.ID, Orient: d.Orient, Ratio: d.Ratio, A: a, B: b}
}

// Size is the container a tree was laid out in, worked back from the size of
// each of its leaves: a [Columns] split is as wide as its children and the
// gap between them, and as tall as the taller one; [Rows] the other way
// round. ok is false when a leaf's size is not known.
//
// It is the inverse of [Tree.Geometry] for a tree that was not zoomed. A
// zoomed leaf fills the whole container, so for a zoomed tree ask that leaf.
func (d *NodeDoc) Size(leaf func(ID) (cols, rows int, ok bool), gap int) (cols, rows int, ok bool) {
	if d == nil {
		return 0, 0, false
	}
	if d.A == nil && d.B == nil {
		c, r, ok := leaf(d.ID)
		if !ok || c < 1 || r < 1 {
			return 0, 0, false
		}
		return c, r, true
	}
	ac, ar, aok := d.A.Size(leaf, gap)
	bc, br, bok := d.B.Size(leaf, gap)
	if !aok || !bok {
		return 0, 0, false
	}
	if d.Orient == Rows {
		return max(ac, bc), ar + gap + br, true
	}
	return ac + gap + bc, max(ar, br), true
}
