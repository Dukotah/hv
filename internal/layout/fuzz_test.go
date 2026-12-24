package layout

import (
	"bytes"
	"testing"

	"github.com/Dukotah/hv/internal/pane"
)

// Fuzz targets for layout documents (issue #73). A layout document is read
// from the daemon's handoff on upgrade and from the wire on reattach, so Decode
// and DecodeTree parse untrusted bytes.
//
// Run one locally with, for example:
//
//	go test -run='^$' -fuzz='^FuzzDecode$' -fuzztime=60s ./internal/layout

// fuzzOuters are the containers every decoded tree is laid out in: an ordinary
// terminal, a tiny one that cannot honour any minimum, and an empty one.
var fuzzOuters = []pane.Region{
	{Width: 120, Height: 40},
	{X: 3, Y: 2, Width: 7, Height: 3},
	{},
}

func seedLayouts(t testing.TB) [][]byte {
	var out [][]byte
	s := NewSet("main", DefaultConstraints)
	w := s.Active()
	for _, id := range []ID{"a", "b", "c"} {
		if err := w.Tree.Add(id, Columns); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Tree.Add("d", Rows); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("f", pane.Region{X: 1, Y: 1, Width: 20, Height: 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("second"); err != nil {
		t.Fatal(err)
	}
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, b)
	e, err := NewSet("empty", Constraints{MinWidth: 1, MinHeight: 1, Gap: 1}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	return append(out, e,
		[]byte(`{"v":1,"constraints":{"minWidth":10,"minHeight":3,"gap":0},"active":0,"workspaces":[{"name":"main","seq":1,"focus":"p1","zoom":"p2","root":{"id":"@1","orient":1,"ratio":0.3,"a":{"id":"p1"},"b":{"id":"p2"}}}]}`),
		[]byte(`{"v":1,"active":0,"workspaces":[{"name":"w","root":{"id":"@1","orient":2,"ratio":2,"a":{"id":"x"},"b":{"id":"@1"}}}]}`),
		[]byte(`{"v":1,"constraints":{"minWidth":9223372036854775807,"gap":9223372036854775807},"active":0,"workspaces":[{"name":"w","root":{"id":"@1","orient":1,"a":{"id":"x"},"b":{"id":"y"}}}]}`),
		[]byte(`{"v":2}`),
	)
}

// checkTree is what every decoded tree must satisfy in every container: the
// leaves tile it exactly, nothing escapes, nothing is negative (checkExact, the
// same property the random-tree suite asserts), and the zoomed and focused ids,
// when set, are leaves of this tree.
func checkTree(t *testing.T, tr *Tree, what string) {
	t.Helper()
	for _, outer := range fuzzOuters {
		checkExact(t, tr, outer, what)
		_ = tr.Geometry(outer)
	}
	if z, ok := tr.Zoomed(); ok && !tr.IsLeaf(z) {
		t.Fatalf("%s: zoomed id %q is not a leaf", what, z)
	}
	if f := tr.Focus(); f != "" && !tr.IsLeaf(f) {
		t.Fatalf("%s: focus %q is not a leaf", what, f)
	}
	if !tr.Empty() && tr.Focus() == "" {
		t.Fatalf("%s: a non-empty tree has no focus", what)
	}
}

// FuzzDecode feeds arbitrary bytes to Decode. Properties, for every document
// that decodes:
//   - it re-encodes, and the re-encoding decodes to a set that encodes to the
//     same bytes (Encode is a fixpoint after one Decode);
//   - every workspace tree tiles every container exactly;
//   - a pane id is in at most one workspace;
//   - one more split still leaves a set that encodes and decodes, so a
//     document cannot plant an id the tree will later collide with.
func FuzzDecode(f *testing.F) {
	for _, b := range seedLayouts(f) {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := Decode(b)
		if err != nil {
			if s != nil {
				t.Fatal("Decode returned a set AND an error")
			}
			return
		}
		enc, err := s.Encode()
		if err != nil {
			t.Fatalf("encode of a decoded set: %v", err)
		}
		s2, err := Decode(enc)
		if err != nil {
			t.Fatalf("a re-encoded set does not decode: %v\n%s", err, enc)
		}
		enc2, err := s2.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(enc, enc2) {
			t.Fatalf("encoding is not stable across a decode:\n%s\n%s", enc, enc2)
		}

		owner := map[ID]string{}
		for _, name := range s.Names() {
			w, err := s.Workspace(name)
			if err != nil {
				t.Fatal(err)
			}
			checkTree(t, w.Tree, name)
			for _, id := range w.Panes() {
				if prev, dup := owner[id]; dup {
					t.Fatalf("pane %q is in workspaces %q and %q", id, prev, name)
				}
				owner[id] = name
			}
		}

		w := s.Active()
		if err := w.Tree.Add("fuzz-new-pane", Columns); err == nil {
			out, err := s.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Decode(out); err != nil {
				t.Fatalf("a decoded set plus one split no longer decodes: %v\n%s", err, out)
			}
			checkTree(t, w.Tree, "after a split")
		}
	})
}

// FuzzDecodeTree is FuzzDecode for the single-tree form, under a fuzzed set of
// constraints.
func FuzzDecodeTree(f *testing.F) {
	tr, err := New("a", DefaultConstraints)
	if err != nil {
		f.Fatal(err)
	}
	_ = tr.Add("b", Rows)
	b, err := tr.EncodeTree()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b, 10, 3, 0)
	f.Add([]byte(`{"name":"tree","seq":0,"root":{"id":"a"}}`), 1, 1, 1)
	f.Add([]byte(`{"root":{"id":"@1","orient":1,"a":{"id":"a"},"b":null}}`), 0, 0, -1)
	f.Fuzz(func(t *testing.T, b []byte, minW, minH, gap int) {
		// The constraints are the caller's, not the document's, so they are
		// kept to what a caller could plausibly pass.
		c := Constraints{MinWidth: minW%64 - 2, MinHeight: minH%64 - 2, Gap: gap%4 - 1}
		tr, err := DecodeTree(b, c)
		if err != nil {
			return
		}
		checkTree(t, tr, "tree")
		enc, err := tr.EncodeTree()
		if err != nil {
			t.Fatal(err)
		}
		again, err := DecodeTree(enc, tr.Constraints())
		if err != nil {
			t.Fatalf("a re-encoded tree does not decode: %v\n%s", err, enc)
		}
		enc2, err := again.EncodeTree()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(enc, enc2) {
			t.Fatalf("tree encoding is not stable:\n%s\n%s", enc, enc2)
		}
	})
}
