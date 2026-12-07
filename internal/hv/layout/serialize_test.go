package layout

import (
	"encoding/json"
	"errors"
	"math/rand"
	"strings"
	"testing"
)

// buildSet makes a set exercising every serialisable feature: two workspaces, a
// nested tree with a non-default ratio, a zoom, a focus, and two floats.
func buildSet(t *testing.T) *Set {
	t.Helper()
	c := Constraints{MinWidth: 4, MinHeight: 2, Gap: 1}
	s := NewSet("main", c)
	w := s.Active()
	if err := w.Tree.Add("a", Columns); err != nil {
		t.Fatal(err)
	}
	if err := w.Tree.Add("b", Columns); err != nil {
		t.Fatal(err)
	}
	if err := w.Tree.Add("cc", Rows); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Tree.ResizeSplit(w.Tree.Root(), 7, rect(0, 0, 80, 24)); err != nil {
		t.Fatal(err)
	}
	if err := w.Tree.Zoom("b"); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("inbox", rect(2, 1, 30, 9)); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFloat("help", rect(4, 2, 10, 4)); err != nil {
		t.Fatal(err)
	}
	if err := w.SetFocus("help"); err != nil {
		t.Fatal(err)
	}

	two, err := s.Add("agents")
	if err != nil {
		t.Fatal(err)
	}
	if err := two.Tree.Add("x", Rows); err != nil {
		t.Fatal(err)
	}
	if err := two.Tree.Add("y", Rows); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate("agents"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSetRoundTripsByteEqual(t *testing.T) {
	s := buildSet(t)
	b1, err := s.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	rt, err := Decode(b1)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	b2, err := rt.Encode()
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("round trip is not byte-equal:\n%s\n%s", b1, b2)
	}

	// And everything observable came back.
	if rt.Len() != 2 || rt.ActiveIndex() != s.ActiveIndex() || rt.Constraints() != s.Constraints() {
		t.Fatalf("set metadata lost: %d workspaces, active %d, %+v", rt.Len(), rt.ActiveIndex(), rt.Constraints())
	}
	outer := rect(0, 0, 80, 24)
	for i, want := range s.spaces {
		got := rt.spaces[i]
		if got.Name != want.Name {
			t.Fatalf("workspace %d name = %q, want %q", i, got.Name, want.Name)
		}
		if got.Focus() != want.Focus() {
			t.Fatalf("workspace %q focus = %q, want %q", got.Name, got.Focus(), want.Focus())
		}
		wz, wok := want.Tree.Zoomed()
		gz, gok := got.Tree.Zoomed()
		if wz != gz || wok != gok {
			t.Fatalf("workspace %q zoom = %q %v, want %q %v", got.Name, gz, gok, wz, wok)
		}
		gr, gorder := got.Geometry(outer)
		wr, worder := want.Geometry(outer)
		if !sameGeometry(gr, wr) {
			t.Fatalf("workspace %q geometry changed:\n%v\n%v", got.Name, gr, wr)
		}
		if strings.Join(idsToStrings(gorder), ",") != strings.Join(idsToStrings(worder), ",") {
			t.Fatalf("workspace %q paint order = %v, want %v", got.Name, gorder, worder)
		}
		// Split ids survive, so a client's stored divider reference still works.
		if got.Tree.Root() != want.Tree.Root() {
			t.Fatalf("workspace %q root id = %q, want %q", got.Name, got.Tree.Root(), want.Tree.Root())
		}
		// And the next split id does not collide with a restored one.
		if got.Tree.seq != want.Tree.seq {
			t.Fatalf("workspace %q seq = %d, want %d", got.Name, got.Tree.seq, want.Tree.seq)
		}
	}
	assertNoDanglingParents(t, rt.spaces[0].Tree)
}

func idsToStrings(ids []ID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

func TestRestoredTreeKeepsGeneratingFreshSplitIDs(t *testing.T) {
	s := buildSet(t)
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	w := rt.spaces[0]
	before := len(w.Tree.index)
	if err := w.Tree.Split("a", Rows, "new"); err != nil {
		t.Fatalf("split after restore: %v", err)
	}
	if len(w.Tree.index) != before+2 {
		t.Fatalf("index grew by %d, want 2", len(w.Tree.index)-before)
	}
	assertNoDanglingParents(t, w.Tree)
	checkExact(t, w.Tree, rect(0, 0, 80, 24), "after restore")
}

func TestDecodeRejectsBadDocuments(t *testing.T) {
	good := func() Document {
		s := buildSet(t)
		return s.Doc()
	}

	cases := map[string]func(d *Document){
		"no workspaces":    func(d *Document) { d.Workspaces = nil },
		"active too high":  func(d *Document) { d.Active = 99 },
		"active negative":  func(d *Document) { d.Active = -1 },
		"future version":   func(d *Document) { d.Version = Version + 1 },
		"empty name":       func(d *Document) { d.Workspaces[0].Name = "" },
		"duplicate name":   func(d *Document) { d.Workspaces[1].Name = d.Workspaces[0].Name },
		"split one child":  func(d *Document) { d.Workspaces[0].Root.B = nil },
		"leaf with orient": func(d *Document) { d.Workspaces[0].Root.A.Orient = Columns },
		"bad orient":       func(d *Document) { d.Workspaces[0].Root.Orient = Orient(42) },
		"duplicate id":     func(d *Document) { d.Workspaces[0].Root.A.ID = d.Workspaces[0].Root.B.ID },
		"empty node id":    func(d *Document) { d.Workspaces[0].Root.A.ID = "" },
		"empty float id":   func(d *Document) { d.Workspaces[0].Floats[0].ID = "" },
		"float shadows id": func(d *Document) { d.Workspaces[0].Floats[0].ID = d.Workspaces[0].Root.A.ID },
		"float duplicate":  func(d *Document) { d.Workspaces[0].Floats[1].ID = d.Workspaces[0].Floats[0].ID },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			d := good()
			mutate(&d)
			if _, err := FromDoc(d); !errors.Is(err, ErrDocument) {
				t.Fatalf("FromDoc accepted %s (err = %v)", name, err)
			}
		})
	}

	if _, err := Decode([]byte("{not json")); err == nil {
		t.Fatal("Decode accepted garbage")
	}
	if _, err := DecodeTree([]byte("{nope"), flat); err == nil {
		t.Fatal("DecodeTree accepted garbage")
	}
}

func TestDecodeToleratesUnknownFieldsAndOlderVersions(t *testing.T) {
	s := buildSet(t)
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	raw["somethingFromTheFuture"] = []any{1, 2, 3}
	raw["v"] = 0 // an older document
	patched, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Decode(patched)
	if err != nil {
		t.Fatalf("decode with unknown fields: %v", err)
	}
	if rt.Len() != 2 {
		t.Fatalf("workspaces = %d", rt.Len())
	}
}

func TestDecodeRepairsStaleFocusAndZoom(t *testing.T) {
	s := buildSet(t)
	d := s.Doc()
	d.Workspaces[0].Focus = "gone"
	d.Workspaces[0].Zoom = "also-gone"
	d.Workspaces[0].FloatFocus = "vanished"
	rt, err := FromDoc(d)
	if err != nil {
		t.Fatalf("FromDoc: %v", err)
	}
	w := rt.spaces[0]
	if _, ok := w.Tree.Zoomed(); ok {
		t.Fatal("a stale zoom id survived")
	}
	if f := w.Focus(); f == "" || !w.Tree.IsLeaf(f) {
		t.Fatalf("focus was not repaired: %q", f)
	}
}

func TestEmptyWorkspaceRoundTrips(t *testing.T) {
	s := NewSet("empty", DefaultConstraints)
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !rt.Active().Tree.Empty() || rt.Active().Name != "empty" {
		t.Fatalf("round trip = %+v", rt.Names())
	}
	b2, err := rt.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != string(b2) {
		t.Fatalf("not byte-equal:\n%s\n%s", b, b2)
	}
}

func TestEncodeTreeRoundTripsRandomTrees(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	for i := 0; i < 40; i++ {
		c := randomConstraints(rng)
		tr, ids := randomTree(rng, 1+rng.Intn(20), c)
		if err := tr.SetFocus(ids[rng.Intn(len(ids))]); err != nil {
			t.Fatal(err)
		}
		if rng.Intn(2) == 1 {
			if err := tr.Zoom(ids[rng.Intn(len(ids))]); err != nil {
				t.Fatal(err)
			}
		}
		b, err := tr.EncodeTree()
		if err != nil {
			t.Fatal(err)
		}
		rt, err := DecodeTree(b, c)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		b2, err := rt.EncodeTree()
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != string(b2) {
			t.Fatalf("iteration %d not byte-equal:\n%s\n%s", i, b, b2)
		}
		outer := rect(0, 0, 40+rng.Intn(100), 10+rng.Intn(30))
		if !sameGeometry(tr.Geometry(outer), rt.Geometry(outer)) {
			t.Fatalf("iteration %d: geometry changed across a round trip", i)
		}
		if tr.Focus() != rt.Focus() {
			t.Fatalf("iteration %d: focus %q -> %q", i, tr.Focus(), rt.Focus())
		}
	}
}

func TestDocumentIsPlainReadableJSON(t *testing.T) {
	s := NewSet("main", flat)
	if err := s.Active().Tree.Add("a", Columns); err != nil {
		t.Fatal(err)
	}
	if err := s.Active().Tree.Add("b", Columns); err != nil {
		t.Fatal(err)
	}
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"v":1`, `"workspaces"`, `"name":"main"`, `"id":"a"`, `"orient":1`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("encoded document is missing %s:\n%s", want, b)
		}
	}
}
