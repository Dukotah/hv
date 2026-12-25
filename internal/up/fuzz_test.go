package up

import (
	"errors"
	"testing"

	"github.com/Dukotah/hv/internal/layout"
)

// FuzzParse: a file is untrusted bytes (docs/ROADMAP.md, "Untrusted bytes
// fail closed"). Parse returns an error or a file, never panics; every error
// is an *Error with a position inside the file; and every file it accepts
// turns into layout trees that layout itself accepts.
func FuzzParse(f *testing.F) {
	f.Add([]byte(good))
	f.Add([]byte(`{"sessions": [{"name": "a", "layout": {}}]}`))
	f.Add([]byte(`{"sessions": [{"name": "a", "layout": {"split": "rows", "panes": [{}, {"split": "columns", "panes": [{}, {}, {}]}]}}]}`))
	f.Add([]byte(`{"sessions": [`))
	f.Add([]byte(`[[[[[[[[`))
	f.Fuzz(func(t *testing.T, data []byte) {
		file, err := Parse("hv.json", "/x/hv.json", data)
		if err != nil {
			if file != nil {
				t.Fatal("a file and an error")
			}
			var multi interface{ Unwrap() []error }
			if !errors.As(err, &multi) {
				t.Fatalf("error %T is not a joined list", err)
			}
			lines := newLines(data)
			last := lines.pos(len(data))
			for _, e := range multi.Unwrap() {
				var pe *Error
				if !errors.As(e, &pe) {
					t.Fatalf("error %T is not an *Error", e)
				}
				if pe.Pos.Line < 0 || pe.Pos.Line > last.Line {
					t.Fatalf("error at line %d of a %d-line file: %v", pe.Pos.Line, last.Line, pe)
				}
			}
			return
		}
		for _, s := range file.Sessions {
			tree, panes := s.Tree()
			if len(panes) != len(s.Panes()) {
				t.Fatalf("%d leaves for %d panes", len(panes), len(s.Panes()))
			}
			if _, err := layout.FromDoc(layout.Document{Version: layout.Version, Workspaces: []layout.WorkspaceDoc{tree}}); err != nil {
				t.Fatalf("an accepted file made an invalid layout: %v", err)
			}
		}
	})
}
