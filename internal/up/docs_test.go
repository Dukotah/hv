package up

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The example in docs/ parses, and the published schema names exactly the
// fields the parser knows, so editor completion never offers a field hv up
// refuses or misses one it takes.
func TestTheDocsAgreeWithTheParser(t *testing.T) {
	ex := filepath.Join("..", "..", "docs", "hv.example.json")
	f, err := Load("hv.example.json", ex)
	if err != nil {
		t.Fatalf("docs/hv.example.json: %v", err)
	}
	if len(f.Sessions) != 3 {
		t.Fatalf("%d sessions in the example", len(f.Sessions))
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "hv-up.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
		Defs       map[string]struct {
			Properties map[string]any `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	for _, c := range []struct {
		name string
		got  map[string]any
		want []string
	}{
		{"file", schema.Properties, []string{"$schema", "sessions"}},
		{"session", schema.Defs["session"].Properties, []string{"layout", "name", "prompt"}},
		{"split", schema.Defs["split"].Properties, []string{"panes", "ratio", "split"}},
		{"pane", schema.Defs["pane"].Properties, []string{"agent", "command", "dir", "focus", "name", "worktree"}},
	} {
		if got := keys(c.got); !slices.Equal(got, c.want) {
			t.Errorf("schema %s fields = %v, parser knows %v", c.name, got, c.want)
		}
	}
}
