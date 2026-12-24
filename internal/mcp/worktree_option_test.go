package mcp

import (
	"encoding/json"
	"testing"
)

// The worktree argument is declared as a string (some MCP clients reject a
// schema whose type is a list), but booleans are still read.
func TestWorktreeOption(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct {
		raw     string
		none    bool
		name    string
		wantErr bool
	}{
		{raw: ``, none: true},
		{raw: `null`, none: true},
		{raw: `false`, none: true},
		{raw: `""`, none: true},
		{raw: `"false"`, none: true},
		{raw: `true`},
		{raw: `"auto"`},
		{raw: `"true"`},
		{raw: `"api"`, name: "api"},
		{raw: `"../x"`, wantErr: true},
		{raw: `3`, wantErr: true},
	} {
		o, err := s.worktreeOption(json.RawMessage(tc.raw))
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: no error", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if tc.none != (o == nil) {
			t.Errorf("%s: option = %+v, want none=%v", tc.raw, o, tc.none)
			continue
		}
		if o != nil && o.Name != tc.name {
			t.Errorf("%s: name = %q, want %q", tc.raw, o.Name, tc.name)
		}
	}
}

func TestStartAgentWorktreeSchemaIsAString(t *testing.T) {
	for _, tool := range toolList() {
		if tool.Name != "start_agent" {
			continue
		}
		b, _ := json.Marshal(tool.InputSchema)
		var sch struct {
			Properties map[string]struct {
				Type any `json:"type"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(b, &sch); err != nil {
			t.Fatal(err)
		}
		if typ := sch.Properties["worktree"].Type; typ != "string" {
			t.Fatalf("worktree type = %v, want \"string\"", typ)
		}
		return
	}
	t.Fatal("no start_agent tool")
}
