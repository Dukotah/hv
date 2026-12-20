package ui

import (
	"context"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Moving a divider (#13), with the mouse or the resize keys.
//
// Both work on a private copy of the session's tree (treeOf), move the divider
// there with layout's own clamped arithmetic, and send the resulting ratio to
// the Manager once. While a drag is in progress the view paints from the copy,
// so the split follows the pointer; the agents are not resized until the
// release, because resizing a pty on every motion event makes a TUI redraw
// itself dozens of times for nothing.

// dividerDrag is a drag in progress.
type dividerDrag struct {
	split  layout.ID
	orient layout.Orient
	tree   *layout.Tree // the private copy being dragged
	moved  bool
}

// keyStep is how far one resize key moves a divider: two columns or one row,
// so that the two axes feel about the same on a terminal's tall cells.
func keyStep(d layout.Dir) int {
	if d == layout.Left || d == layout.Right {
		return 2
	}
	return 1
}

// ratioSetter returns the Manager's divider-moving ability and a private copy
// of the session's tree, or a reason the divider cannot be moved.
func (pv *paneView) ratioSetter() (session.RatioSetter, *layout.Tree, string) {
	if pv.grid {
		return nil, nil, "the grid sizes its tiles itself"
	}
	rs, ok := pv.mgr.(session.RatioSetter)
	if !ok || pv.mgr == nil {
		return nil, nil, "this view cannot resize splits"
	}
	t := treeOf(pv.info)
	if t == nil {
		return nil, nil, "resizing a split needs the daemon to report its layout: restart it on this version of hv"
	}
	if _, zoomed := t.Zoomed(); zoomed {
		return nil, nil, "unzoom first (" + pv.prefixHint("z") + ")"
	}
	return rs, t, ""
}

// dividerAt finds the divider under a cell: the innermost split whose two
// children's facing borders (and any gap between them) contain the point.
func dividerAt(t *layout.Tree, outer pane.Region, x, y int) (layout.ID, layout.Orient, bool) {
	nodes := t.Nodes(outer)
	var best layout.ID
	var bestOrient layout.Orient
	bestArea := -1
	for id, r := range nodes {
		info, err := t.Info(id)
		if err != nil || info.Leaf {
			continue
		}
		a, okA := nodes[info.A]
		b, okB := nodes[info.B]
		if !okA || !okB {
			continue
		}
		var hit bool
		switch info.Orient {
		case layout.Columns:
			hit = y >= r.Y && y < r.Y+r.Height && x >= a.X+a.Width-1 && x <= b.X
		case layout.Rows:
			hit = x >= r.X && x < r.X+r.Width && y >= a.Y+a.Height-1 && y <= b.Y
		}
		if area := r.Width * r.Height; hit && (bestArea < 0 || area < bestArea) {
			best, bestOrient, bestArea = id, info.Orient, area
		}
	}
	return best, bestOrient, bestArea >= 0
}

// startDrag begins a drag if the press is on a divider. It reports whether the
// press was taken; a press anywhere else is the pane's, as it always was.
func (pv *paneView) startDrag(x, y int) bool {
	if pv.grid || pv.copy != nil {
		return false
	}
	t := treeOf(pv.info)
	if t == nil {
		return false
	}
	if _, zoomed := t.Zoomed(); zoomed {
		return false
	}
	split, o, ok := dividerAt(t, pv.outer(), x, y)
	if !ok {
		return false
	}
	pv.drag = &dividerDrag{split: split, orient: o, tree: t}
	return true
}

// dragTo moves the dragged divider so the first child's last cell is under the
// pointer, as far as the panes' minimum sizes allow.
func (pv *paneView) dragTo(x, y int) {
	d := pv.drag
	info, err := d.tree.Info(d.split)
	if err != nil {
		return
	}
	outer := pv.outer()
	a := d.tree.Nodes(outer)[info.A]
	delta := x - (a.X + a.Width - 1)
	if d.orient == layout.Rows {
		delta = y - (a.Y + a.Height - 1)
	}
	if delta == 0 {
		return
	}
	if applied, err := d.tree.ResizeSplit(d.split, delta, outer); err == nil && applied != 0 {
		d.moved = true
		pv.full = true
	}
}

// dropDivider ends a drag. A divider that moved is sent to the Manager, once.
func (pv *paneView) dropDivider() tea.Cmd {
	d := pv.drag
	pv.drag = nil
	pv.full = true
	if !d.moved {
		return nil
	}
	rs, ok := pv.mgr.(session.RatioSetter)
	if !ok || pv.mgr == nil {
		pv.status = "this view cannot resize splits"
		return nil
	}
	return pv.commitRatio(rs, d.tree, d.split)
}

// resizeKey moves the divider on the focused pane's side d by one step: the
// border on that side outward if there is one, otherwise the opposite border
// inward. Either way the divider travels towards d, as tmux's resize-pane does.
func (pv *paneView) resizeKey(d layout.Dir) tea.Cmd {
	rs, t, why := pv.ratioSetter()
	if why != "" {
		pv.status = why
		pv.scr.dirty = true
		return nil
	}
	leaf, outer, step := pv.focused(), pv.outer(), keyStep(d)
	split, _, err := t.BorderSplit(leaf, d)
	if err == nil {
		_, err = t.ResizeBorder(leaf, d, step, outer)
	} else if back := opposite(d); back != 0 {
		if split, _, err = t.BorderSplit(leaf, back); err == nil {
			_, err = t.ResizeBorder(leaf, back, -step, outer)
		}
	}
	if err != nil {
		if split == "" {
			pv.status = "no divider to move that way"
		} else {
			pv.status = "that divider is as far as the panes' minimum size allows"
		}
		pv.scr.dirty = true
		return nil
	}
	return pv.commitRatio(rs, t, split)
}

// commitRatio sends a moved split's ratio and shows the moved tree straight
// away, until the next sync replaces it with the Manager's own. Without that the
// divider would snap back for the length of a round trip.
func (pv *paneView) commitRatio(rs session.RatioSetter, t *layout.Tree, split layout.ID) tea.Cmd {
	info, err := t.Info(split)
	if err != nil {
		return nil
	}
	if enc, err := t.EncodeTree(); err == nil {
		pv.info.Layout = enc
	}
	pv.full = true
	sid, ratio := pv.sid, info.Ratio
	return pv.mgrCmd("resize split", func(ctx context.Context) error {
		return rs.SetRatio(ctx, sid, split, ratio)
	})
}

func opposite(d layout.Dir) layout.Dir {
	switch d {
	case layout.Left:
		return layout.Right
	case layout.Right:
		return layout.Left
	case layout.Up:
		return layout.Down
	case layout.Down:
		return layout.Up
	}
	return 0
}
