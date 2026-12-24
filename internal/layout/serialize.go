package layout

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Dukotah/hv/internal/pane"
)

// Version is the layout document version this build writes. Bump it when the
// meaning of an existing field changes; adding an optional field does not need
// a bump, because decoding ignores unknown fields.
const Version = 1

// Document is the on-the-wire form of a [Set]: what the daemon persists so a
// layout survives a restart, and what it sends a reattaching client. It is
// ordinary JSON with no pointers into the live tree, and it round-trips
// byte-equal — Encode(Decode(b)) == b for every b this package wrote.
type Document struct {
	Version     int            `json:"v"`
	Constraints Constraints    `json:"constraints"`
	Active      int            `json:"active"`
	Workspaces  []WorkspaceDoc `json:"workspaces"`
}

// WorkspaceDoc is one workspace inside a [Document].
type WorkspaceDoc struct {
	Name       string   `json:"name"`
	Seq        int      `json:"seq"`
	Focus      ID       `json:"focus,omitempty"`
	FloatFocus ID       `json:"floatFocus,omitempty"`
	Zoom       ID       `json:"zoom,omitempty"`
	Root       *NodeDoc `json:"root,omitempty"`
	Floats     []Float  `json:"floats,omitempty"`
}

// NodeDoc is one tree node inside a [WorkspaceDoc]. A leaf has no children and
// no orientation; a split has both children and a ratio.
type NodeDoc struct {
	ID     ID       `json:"id"`
	Orient Orient   `json:"orient,omitempty"`
	Ratio  float64  `json:"ratio,omitempty"`
	A      *NodeDoc `json:"a,omitempty"`
	B      *NodeDoc `json:"b,omitempty"`
}

// ErrDocument means a layout document is not self-consistent: a split with one
// child, a duplicate id (within a workspace OR the same pane id in two
// workspaces), an unknown orientation, an active index out of range. It is
// always a rejected document, never a partially applied one.
var ErrDocument = errors.New("layout: invalid layout document")

// Doc returns the serialisable form of the set.
func (s *Set) Doc() Document {
	d := Document{Version: Version, Constraints: s.c, Active: s.active}
	d.Workspaces = make([]WorkspaceDoc, 0, len(s.spaces))
	for _, w := range s.spaces {
		wd := WorkspaceDoc{
			Name:       w.Name,
			Seq:        w.Tree.seq,
			Focus:      w.Tree.focus,
			FloatFocus: w.focus,
			Zoom:       w.Tree.zoom,
			Root:       nodeDocOf(w.Tree.root),
		}
		if len(w.floats) > 0 {
			wd.Floats = append([]Float(nil), w.floats...)
		}
		d.Workspaces = append(d.Workspaces, wd)
	}
	return d
}

func nodeDocOf(n *node) *NodeDoc {
	if n == nil {
		return nil
	}
	d := &NodeDoc{ID: n.id}
	if !n.isLeaf() {
		d.Orient, d.Ratio = n.orient, n.ratio
		d.A, d.B = nodeDocOf(n.a), nodeDocOf(n.b)
	}
	return d
}

// Encode serialises the set as JSON.
func (s *Set) Encode() ([]byte, error) { return json.Marshal(s.Doc()) }

// Decode rebuilds a set from JSON written by [Set.Encode]. A document that is
// not self-consistent is rejected with [ErrDocument] rather than producing a
// half-built tree.
func Decode(b []byte) (*Set, error) {
	var d Document
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("layout: decode: %w", err)
	}
	return FromDoc(d)
}

// FromDoc rebuilds a set from an already-unmarshalled document.
func FromDoc(d Document) (*Set, error) {
	if d.Version > Version {
		return nil, fmt.Errorf("%w: version %d is newer than this build (%d)", ErrDocument, d.Version, Version)
	}
	if len(d.Workspaces) == 0 {
		return nil, fmt.Errorf("%w: no workspaces", ErrDocument)
	}
	if d.Active < 0 || d.Active >= len(d.Workspaces) {
		return nil, fmt.Errorf("%w: active index %d out of range", ErrDocument, d.Active)
	}

	// A document's constraints are untrusted numbers that geometry adds and
	// compares; past pane.MaxDimension they mean nothing on any screen, and at
	// the extreme they overflow the minimum-size sums, so a tree that cannot
	// fit claims it does (found by FuzzDecode).
	if dc := d.Constraints; dc.MinWidth > pane.MaxDimension || dc.MinHeight > pane.MaxDimension || dc.Gap > pane.MaxDimension {
		return nil, fmt.Errorf("%w: constraints %+v exceed %d cells", ErrDocument, dc, pane.MaxDimension)
	}
	c := d.Constraints.normalized()
	s := &Set{c: c, active: d.Active}
	seen := map[string]bool{}
	// Pane ids are unique across the whole set, because the daemon's pane
	// table is per session, not per workspace: the same pane cannot be tiled
	// in two workspaces at once. Split ids are NOT set-wide unique — every
	// tree generates "@1" — so only leaves and floats go in here.
	panes := map[ID]string{}
	claim := func(id ID, ws string) error {
		if other, dup := panes[id]; dup {
			return fmt.Errorf("%w: pane %q appears in workspaces %q and %q", ErrDocument, id, other, ws)
		}
		panes[id] = ws
		return nil
	}
	for _, wd := range d.Workspaces {
		if wd.Name == "" {
			return nil, fmt.Errorf("%w: empty workspace name", ErrDocument)
		}
		if seen[wd.Name] {
			return nil, fmt.Errorf("%w: duplicate workspace %q", ErrDocument, wd.Name)
		}
		seen[wd.Name] = true

		t := NewEmpty(c)
		t.seq = wd.Seq
		root, err := buildNode(wd.Root, nil, t.index)
		if err != nil {
			return nil, err
		}
		t.root = root
		if root != nil {
			for _, l := range t.Leaves() {
				if err := claim(l, wd.Name); err != nil {
					return nil, err
				}
			}
		}
		if wd.Focus != "" && t.IsLeaf(wd.Focus) {
			t.focus = wd.Focus
		} else if root != nil {
			t.focus = firstLeaf(root).id
		}
		if wd.Zoom != "" && t.IsLeaf(wd.Zoom) {
			t.zoom = wd.Zoom
		}

		w := &Workspace{Name: wd.Name, Tree: t}
		for _, f := range wd.Floats {
			if f.ID == "" {
				return nil, fmt.Errorf("%w: float with empty id", ErrDocument)
			}
			if w.HasFloat(f.ID) || t.Has(f.ID) {
				return nil, fmt.Errorf("%w: duplicate id %q", ErrDocument, f.ID)
			}
			if err := claim(f.ID, wd.Name); err != nil {
				return nil, err
			}
			w.floats = append(w.floats, f)
		}
		if wd.FloatFocus != "" && w.HasFloat(wd.FloatFocus) {
			w.focus = wd.FloatFocus
		}
		s.spaces = append(s.spaces, w)
	}
	return s, nil
}

func buildNode(d *NodeDoc, parent *node, index map[ID]*node) (*node, error) {
	if d == nil {
		return nil, nil
	}
	if d.ID == "" {
		return nil, fmt.Errorf("%w: node with empty id", ErrDocument)
	}
	if _, dup := index[d.ID]; dup {
		return nil, fmt.Errorf("%w: duplicate id %q", ErrDocument, d.ID)
	}
	n := &node{id: d.ID, parent: parent}
	index[d.ID] = n

	leaf := d.A == nil && d.B == nil
	if leaf {
		if d.Orient != 0 {
			return nil, fmt.Errorf("%w: leaf %q has an orientation", ErrDocument, d.ID)
		}
		return n, nil
	}
	if d.A == nil || d.B == nil {
		return nil, fmt.Errorf("%w: split %q has one child", ErrDocument, d.ID)
	}
	if !d.Orient.Valid() {
		return nil, fmt.Errorf("%w: split %q orientation %d", ErrDocument, d.ID, uint8(d.Orient))
	}
	n.orient, n.ratio = d.Orient, clampRatio(d.Ratio)
	a, err := buildNode(d.A, n, index)
	if err != nil {
		return nil, err
	}
	b, err := buildNode(d.B, n, index)
	if err != nil {
		return nil, err
	}
	n.a, n.b = a, b
	return n, nil
}

// EncodeTree serialises one tree on its own, for a caller that persists a
// single workspace rather than a whole set.
func (t *Tree) EncodeTree() ([]byte, error) {
	return json.Marshal(WorkspaceDoc{
		Seq:   t.seq,
		Focus: t.focus,
		Zoom:  t.zoom,
		Name:  "tree",
		Root:  nodeDocOf(t.root),
	})
}

// DecodeTree rebuilds a tree written by [Tree.EncodeTree] under constraints c.
func DecodeTree(b []byte, c Constraints) (*Tree, error) {
	var wd WorkspaceDoc
	if err := json.Unmarshal(b, &wd); err != nil {
		return nil, fmt.Errorf("layout: decode tree: %w", err)
	}
	wd.Name = "tree"
	s, err := FromDoc(Document{Version: Version, Constraints: c, Workspaces: []WorkspaceDoc{wd}})
	if err != nil {
		return nil, err
	}
	return s.Active().Tree, nil
}
