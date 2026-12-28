package layout

import (
	"fmt"

	"github.com/Dukotah/hv/internal/pane"
)

// Float is a pane outside the tiling flow: explicit geometry, its own place in
// a stacking order, and no effect on the tiles underneath. It is the natural
// home for the Phase 1 Inbox inside a session, and for anything else that wants
// to appear over a layout without disturbing it.
//
// Rect is the pane's WANTED rectangle. What it gets is Rect clamped into the
// container by [Workspace.Floats], so a container that shrinks never leaves a
// float stranded off-screen, and the wanted rectangle is remembered so growing
// the container back restores it.
type Float struct {
	ID   ID          `json:"id"`
	Rect pane.Region `json:"rect"`
}

// Workspace is one named layout: a tiling tree plus a stack of floats. Several
// live in a [Set], of which exactly one is active.
type Workspace struct {
	Name string
	Tree *Tree

	floats []Float // index order IS stacking order, last is topmost
	focus  ID      // a float id when a float holds focus, else ""
}

// Floats returns the floats in stacking order, bottom first, with each
// rectangle clamped to sit inside outer. Clamping shrinks before it moves: a
// float wider than the container is narrowed to it, never pushed off the edge.
func (w *Workspace) Floats(outer pane.Region) []Float {
	out := make([]Float, 0, len(w.floats))
	for _, f := range w.floats {
		f.Rect = clampRect(f.Rect, outer)
		out = append(out, f)
	}
	return out
}

func clampRect(r, outer pane.Region) pane.Region {
	r.Width = clampInt(r.Width, 0, maxInt(outer.Width, 0))
	r.Height = clampInt(r.Height, 0, maxInt(outer.Height, 0))
	r.X = clampInt(r.X, outer.X, maxInt(outer.X, outer.X+outer.Width-r.Width))
	r.Y = clampInt(r.Y, outer.Y, maxInt(outer.Y, outer.Y+outer.Height-r.Height))
	return r
}

// FloatIDs returns the float ids bottom-first.
func (w *Workspace) FloatIDs() []ID {
	out := make([]ID, len(w.floats))
	for i, f := range w.floats {
		out[i] = f.ID
	}
	return out
}

// HasFloat reports whether the id is a float here.
func (w *Workspace) HasFloat(id ID) bool { _, ok := w.floatAt(id); return ok }

func (w *Workspace) floatAt(id ID) (int, bool) {
	for i, f := range w.floats {
		if f.ID == id {
			return i, true
		}
	}
	return 0, false
}

// AddFloat adds a float on top of the stack. The id must not already be a
// float or a tile in this workspace.
func (w *Workspace) AddFloat(id ID, rect pane.Region) error {
	if id == "" {
		return fmt.Errorf("%w: empty", ErrID)
	}
	if w.HasFloat(id) || w.Tree.Has(id) {
		return fmt.Errorf("%w: %q", ErrExists, id)
	}
	w.floats = append(w.floats, Float{ID: id, Rect: rect})
	w.focus = id
	return nil
}

// RemoveFloat deletes a float.
func (w *Workspace) RemoveFloat(id ID) error {
	i, ok := w.floatAt(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	w.floats = append(w.floats[:i:i], w.floats[i+1:]...)
	if w.focus == id {
		w.focus = ""
	}
	return nil
}

// SetFloatRect replaces a float's wanted rectangle.
func (w *Workspace) SetFloatRect(id ID, rect pane.Region) error {
	i, ok := w.floatAt(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	w.floats[i].Rect = rect
	return nil
}

// MoveFloat nudges a float by a cell delta.
func (w *Workspace) MoveFloat(id ID, dx, dy int) error {
	i, ok := w.floatAt(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	w.floats[i].Rect.X += dx
	w.floats[i].Rect.Y += dy
	return nil
}

// ResizeFloat grows or shrinks a float, never below 1x1.
func (w *Workspace) ResizeFloat(id ID, dw, dh int) error {
	i, ok := w.floatAt(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	w.floats[i].Rect.Width = maxInt(1, w.floats[i].Rect.Width+dw)
	w.floats[i].Rect.Height = maxInt(1, w.floats[i].Rect.Height+dh)
	return nil
}

// RaiseFloat moves a float to the top of the stack.
func (w *Workspace) RaiseFloat(id ID) error {
	i, ok := w.floatAt(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	f := w.floats[i]
	w.floats = append(append(w.floats[:i:i], w.floats[i+1:]...), f)
	return nil
}

// LowerFloat moves a float to the bottom of the stack.
func (w *Workspace) LowerFloat(id ID) error {
	i, ok := w.floatAt(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	f := w.floats[i]
	rest := append(w.floats[:i:i], w.floats[i+1:]...)
	w.floats = append([]Float{f}, rest...)
	return nil
}

// Focus returns the focused pane: a float if one holds focus, else the tree's
// focused tile.
func (w *Workspace) Focus() ID {
	if w.focus != "" && w.HasFloat(w.focus) {
		return w.focus
	}
	return w.Tree.Focus()
}

// SetFocus focuses a float or a tile in this workspace.
func (w *Workspace) SetFocus(id ID) error {
	if w.HasFloat(id) {
		w.focus = id
		return nil
	}
	if err := w.Tree.SetFocus(id); err != nil {
		return err
	}
	w.focus = ""
	return nil
}

// Panes returns every pane id in this workspace: tiles in reading order, then
// floats bottom-first.
func (w *Workspace) Panes() []ID {
	return append(w.Tree.Leaves(), w.FloatIDs()...)
}

// Has reports whether the id is in use in this workspace, as a tile, a float or
// one of the tree's internal split ids. It is the id-collision check; callers
// that mean "is this a movable pane" want [Tree.IsLeaf] or [Workspace.HasFloat].
func (w *Workspace) Has(id ID) bool { return w.Tree.Has(id) || w.HasFloat(id) }

// Remove deletes a pane from this workspace, tile or float.
func (w *Workspace) Remove(id ID) error {
	if w.HasFloat(id) {
		return w.RemoveFloat(id)
	}
	return w.Tree.Remove(id)
}

// Geometry is every visible rectangle in this workspace: the tiles (or the
// zoomed tile alone), with the floats' clamped rectangles layered on top.
// Floats win on id collision, which cannot happen, and the second return value
// gives the stacking order the caller must paint in.
func (w *Workspace) Geometry(outer pane.Region) (rects map[ID]pane.Region, order []ID) {
	rects = w.Tree.Geometry(outer)
	order = w.Tree.Leaves()
	if z, ok := w.Tree.Zoomed(); ok {
		order = []ID{z}
	}
	for _, f := range w.Floats(outer) {
		rects[f.ID] = f.Rect
		order = append(order, f.ID)
	}
	return rects, order
}

// Set is several independent workspaces with exactly one active. The daemon
// holds one Set per session.
type Set struct {
	c      Constraints
	spaces []*Workspace
	active int
}

// NewSet returns a set with one empty workspace named name.
func NewSet(name string, c Constraints) *Set {
	c = c.normalized()
	return &Set{c: c, spaces: []*Workspace{{Name: name, Tree: NewEmpty(c)}}}
}

// Constraints returns the sizing rules every tree in this set shares.
func (s *Set) Constraints() Constraints { return s.c }

// Len returns the number of workspaces.
func (s *Set) Len() int { return len(s.spaces) }

// Names returns the workspace names in order.
func (s *Set) Names() []string {
	out := make([]string, len(s.spaces))
	for i, w := range s.spaces {
		out[i] = w.Name
	}
	return out
}

// Active returns the active workspace. A set always has at least one.
func (s *Set) Active() *Workspace { return s.spaces[s.active] }

// ActiveIndex returns the active workspace's position.
func (s *Set) ActiveIndex() int { return s.active }

// Workspace returns a workspace by name.
func (s *Set) Workspace(name string) (*Workspace, error) {
	for _, w := range s.spaces {
		if w.Name == name {
			return w, nil
		}
	}
	return nil, fmt.Errorf("%w: workspace %q", ErrNotFound, name)
}

// Add appends a new empty workspace. Names are unique within a set.
func (s *Set) Add(name string) (*Workspace, error) {
	if name == "" {
		return nil, fmt.Errorf("%w: empty workspace name", ErrID)
	}
	if _, err := s.Workspace(name); err == nil {
		return nil, fmt.Errorf("%w: workspace %q", ErrExists, name)
	}
	w := &Workspace{Name: name, Tree: NewEmpty(s.c)}
	s.spaces = append(s.spaces, w)
	return w, nil
}

// RenameWorkspace renames an existing workspace in place, preserving its
// position, panes, focus, zoom and active state.
func (s *Set) RenameWorkspace(oldName, newName string) error {
	if newName == "" {
		return fmt.Errorf("%w: empty workspace name", ErrID)
	}
	w, err := s.Workspace(oldName)
	if err != nil {
		return err
	}
	if oldName == newName {
		return nil
	}
	if _, err := s.Workspace(newName); err == nil {
		return fmt.Errorf("%w: workspace %q", ErrExists, newName)
	}
	w.Name = newName
	return nil
}

// RemoveWorkspace deletes a workspace and everything in it. The last workspace
// cannot be removed, because a session always has somewhere to put a pane.
func (s *Set) RemoveWorkspace(name string) error {
	if len(s.spaces) == 1 {
		return fmt.Errorf("layout: cannot remove the last workspace")
	}
	for i, w := range s.spaces {
		if w.Name != name {
			continue
		}
		s.spaces = append(s.spaces[:i:i], s.spaces[i+1:]...)
		if s.active >= len(s.spaces) {
			s.active = len(s.spaces) - 1
		} else if s.active > i {
			s.active--
		}
		return nil
	}
	return fmt.Errorf("%w: workspace %q", ErrNotFound, name)
}

// Activate makes a workspace active by name.
func (s *Set) Activate(name string) error {
	for i, w := range s.spaces {
		if w.Name == name {
			s.active = i
			return nil
		}
	}
	return fmt.Errorf("%w: workspace %q", ErrNotFound, name)
}

// ActivateIndex makes a workspace active by position.
func (s *Set) ActivateIndex(i int) error {
	if i < 0 || i >= len(s.spaces) {
		return fmt.Errorf("%w: workspace index %d", ErrNotFound, i)
	}
	s.active = i
	return nil
}

// Find reports which workspace a pane lives in. A pane id must be unique
// across the whole set: [Tree.Split] and [Workspace.AddFloat] only guard the
// workspace they are called on, so a caller that mints pane ids itself (the
// daemon) must check Find before placing a new pane. [Decode] enforces the
// same rule on documents it did not write.
func (s *Set) Find(id ID) (*Workspace, bool) {
	for _, w := range s.spaces {
		if w.Has(id) {
			return w, true
		}
	}
	return nil, false
}

// MoveLeaf moves a pane to another workspace. A tile is removed from its tree
// and split into the destination's focused tile with orientation o (becoming
// the destination's only tile if it is empty); a float moves as a float,
// keeping its rectangle and landing on top of the destination's stack.
//
// Either the whole move happens or none of it does.
func (s *Set) MoveLeaf(id ID, toName string, o Orient) error {
	dst, err := s.Workspace(toName)
	if err != nil {
		return err
	}
	src, ok := s.Find(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if src == dst {
		return nil
	}

	if src.HasFloat(id) {
		// The collision check comes BEFORE the float is removed from the
		// source. Leaving it to AddFloat would delete the pane from src and
		// have dst reject it — gone from the whole set — which is exactly what
		// this method promises cannot happen.
		if dst.Has(id) {
			return fmt.Errorf("%w: %q", ErrExists, id)
		}
		i, _ := src.floatAt(id)
		rect := src.floats[i].Rect
		if err := src.RemoveFloat(id); err != nil {
			return err
		}
		return dst.AddFloat(id, rect)
	}

	// A split id is reported as not-a-leaf before the collision check, because
	// generated split ids are per-tree and "@1" exists in both workspaces: the
	// useful error for "move @1 to b" is ErrNotLeaf, not ErrExists.
	if !src.Tree.IsLeaf(id) {
		return fmt.Errorf("%w: %q", ErrNotLeaf, id)
	}
	if dst.Has(id) {
		return fmt.Errorf("%w: %q", ErrExists, id)
	}
	if !dst.Tree.Empty() && !o.Valid() {
		return fmt.Errorf("%w: %d", ErrOrient, uint8(o))
	}
	if err := src.Tree.Remove(id); err != nil {
		return err
	}
	if dst.Tree.Empty() {
		return dst.Tree.Add(id, o)
	}
	return dst.Tree.Split(dst.Tree.Focus(), o, id)
}

// Panes returns every pane id in the whole set, workspace order then pane
// order, so a caller can reconcile the set against the daemon's pane table.
func (s *Set) Panes() []ID {
	out := make([]ID, 0, 16)
	for _, w := range s.spaces {
		out = append(out, w.Panes()...)
	}
	return out
}
