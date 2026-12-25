package up

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/roster"
)

const good = `{
  "$schema": "https://example.invalid/hv-up.schema.json",
  "sessions": [
    {
      "name": "api",
      "prompt": "Run the tests and fix what fails.",
      "layout": {
        "split": "columns",
        "ratio": 0.6,
        "panes": [
          { "agent": "claude", "dir": "api", "name": "main", "focus": true },
          {
            "split": "rows",
            "panes": [
              { "agent": "codex", "dir": "api", "worktree": "review" },
              { "command": ["go", "test", "./..."], "dir": "api" },
              { "command": ["sh"] }
            ]
          }
        ]
      }
    },
    { "name": "web", "layout": { "dir": "web" } }
  ]
}
`

func parse(t *testing.T, src string) (*File, error) {
	t.Helper()
	return Parse("hv.json", filepath.Join(t.TempDir(), "hv.json"), []byte(src))
}

func TestParseAGoodFile(t *testing.T) {
	f, err := parse(t, good)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Sessions) != 2 || f.Sessions[0].Name != "api" || f.Sessions[1].Name != "web" {
		t.Fatalf("sessions = %+v", f.Sessions)
	}
	api := f.Sessions[0]
	if api.Prompt == "" || api.Pos.Line != 4 {
		t.Fatalf("api = %+v", api)
	}
	panes := api.Panes()
	if len(panes) != 4 {
		t.Fatalf("%d panes, want 4", len(panes))
	}
	if p := panes[0]; p.Agent != "claude" || !p.Focus || p.Name != "main" || p.Abs != filepath.Join(f.Dir, "api") {
		t.Fatalf("first pane = %+v", p)
	}
	if p := panes[1]; p.Worktree != "review" || p.Agent != "codex" {
		t.Fatalf("second pane = %+v", p)
	}
	if p := panes[2]; strings.Join(p.Command, " ") != "go test ./..." {
		t.Fatalf("third pane = %+v", p)
	}
	if p := panes[3]; p.Dir != "." || p.Abs != f.Dir {
		t.Fatalf("a pane with no dir is in the file's folder: %+v", p)
	}
	if web := f.Sessions[1].Panes(); len(web) != 1 || web[0].Agent != "" {
		t.Fatalf("web = %+v", web)
	}
}

// The layout handed to session.Build: a three-way split is nested two-way
// splits that share the space evenly, the written ratio is kept, and the
// focus is the pane the file focused.
func TestTreeIsWhatBuildTakes(t *testing.T) {
	f, err := parse(t, good)
	if err != nil {
		t.Fatal(err)
	}
	tree, panes := f.Sessions[0].Tree()
	if _, err := layout.FromDoc(layout.Document{Version: layout.Version, Workspaces: []layout.WorkspaceDoc{tree}}); err != nil {
		t.Fatalf("the tree is not a valid layout: %v", err)
	}
	r := tree.Root
	if r.Orient != layout.Columns || r.Ratio != 0.6 {
		t.Fatalf("root = %+v", r)
	}
	if r.B.Orient != layout.Rows || r.B.Ratio < 0.333 || r.B.Ratio > 0.334 {
		t.Fatalf("the three-way split's first share = %v, want 1/3", r.B.Ratio)
	}
	if r.B.B.Orient != layout.Rows || r.B.B.Ratio != 0.5 {
		t.Fatalf("the rest = %+v, want an even two-way split", r.B.B)
	}
	if got := r.Leaves(); len(got) != 4 || len(panes) != 4 {
		t.Fatalf("leaves %v, panes %d", got, len(panes))
	}
	if panes[tree.Focus].Name != "main" {
		t.Fatalf("focus %s is not the focused pane", tree.Focus)
	}
	one, _ := f.Sessions[1].Tree()
	if one.Root.A != nil || one.Focus != one.Root.ID {
		t.Fatalf("a one-pane session = %+v", one)
	}
}

func TestParseNamesTheLineOfEachProblem(t *testing.T) {
	cases := []struct {
		name, src string
		want      []string // each must appear in the error
	}{
		{"not json", "{\n  \"sessions\": [\n    {,\n", []string{"hv.json:3:"}},
		{"truncated", `{"sessions": [`, []string{"ends before"}},
		{"trailing text", "{\"sessions\": []}\n{}", []string{"hv.json:2:1", "after the end"}},
		{"unknown top field", "{\n  \"session\": []\n}", []string{"hv.json:2:3", "session: is not a field", "hv.json:1:1", "no \"sessions\""}},
		{"empty", `{"sessions": []}`, []string{"hv.json:1:14", "is empty"}},
		{"no name", "{\"sessions\": [\n  {\"layout\": {}}\n]}", []string{"hv.json:2:3", "sessions[0]: has no \"name\""}},
		{"duplicate name", "{\"sessions\": [\n {\"name\": \"a\", \"layout\": {}},\n {\"name\": \"a\", \"layout\": {}}\n]}", []string{"hv.json:3:11", "sessions[1].name", "line 2"}},
		{"duplicate key", "{\"sessions\": [{\"name\": \"a\",\n \"name\": \"b\", \"layout\": {}}]}", []string{"hv.json:2:2", "given twice"}},
		{"no layout", `{"sessions": [{"name": "a"}]}`, []string{"has no \"layout\""}},
		{"bad split", "{\"sessions\": [{\"name\": \"a\", \"layout\":\n {\"split\": \"diagonal\", \"panes\": [{}, {}]}}]}", []string{"hv.json:2:12", "layout.split", "\"columns\""}},
		{"one pane split", `{"sessions": [{"name": "a", "layout": {"split": "rows", "panes": [{}]}}]}`, []string{"needs at least 2"}},
		{"panes without split", `{"sessions": [{"name": "a", "layout": {"panes": [{}, {}]}}]}`, []string{"no \"split\""}},
		{"ratio out of range", "{\"sessions\": [{\"name\": \"a\", \"layout\": {\"split\": \"rows\",\n  \"ratio\": 1.5, \"panes\": [{}, {}]}}]}", []string{"hv.json:2:12", "layout.ratio", "0.1 to 0.9"}},
		{"ratio on three", `{"sessions": [{"name": "a", "layout": {"split": "rows", "ratio": 0.3, "panes": [{}, {}, {}]}}]}`, []string{"exactly 2"}},
		{"agent and command", `{"sessions": [{"name": "a", "layout": {"agent": "claude", "command": ["sh"]}}]}`, []string{"not both"}},
		{"command not a list", `{"sessions": [{"name": "a", "layout": {"command": "go test"}}]}`, []string{"list of strings"}},
		{"bad worktree", `{"sessions": [{"name": "a", "layout": {"worktree": "../up"}}]}`, []string{"layout.worktree", "not a usable worktree name"}},
		{"two focused", "{\"sessions\": [{\"name\": \"a\", \"layout\": {\"split\": \"rows\", \"panes\": [\n {\"focus\": true},\n {\"focus\": true}]}}]}", []string{"hv.json:3:2", "panes[1].focus", "line 2"}},
		{"unknown pane field", "{\"sessions\": [{\"name\": \"a\", \"layout\": {\n \"agnet\": \"claude\"}}]}", []string{"hv.json:2:2", "layout.agnet"}},
		{"wrong type", `{"sessions": [{"name": 7, "layout": {}}]}`, []string{"sessions[0].name: must be a string, not a number"}},
		{"prompt to a command", `{"sessions": [{"name": "a", "prompt": "hi", "layout": {"command": ["sh"]}}]}`, []string{"runs a command"}},
		{"control in name", `{"sessions": [{"name": "a\u0007", "layout": {}}]}`, []string{"control character"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := parse(t, c.src)
			if err == nil {
				t.Fatalf("parsed: %+v", f)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
			var e *Error
			if !errors.As(err, &e) {
				t.Errorf("error %T is not an *Error", err)
			}
		})
	}
}

func TestParseRefusesAnOversizedOrDeepFile(t *testing.T) {
	if _, err := parse(t, strings.Repeat(" ", MaxSize+1)); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("oversized: %v", err)
	}
	deep := strings.Repeat("[", 200) + strings.Repeat("]", 200)
	if _, err := parse(t, deep); err == nil || !strings.Contains(err.Error(), "nested") {
		t.Fatalf("deep: %v", err)
	}
}

func resolver(agent string) ([]string, error) {
	switch agent {
	case "", "claude":
		return []string{"claude"}, nil
	case "codex":
		return []string{"codex"}, nil
	}
	return nil, errors.New("config: no agent called " + agent)
}

// A folder that does not exist is an error before anything starts, and
// names the line the folder is on; so is an agent nobody knows.
func TestCheckNamesAMissingFolderAndAnUnknownAgent(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "{\"sessions\": [{\"name\": \"a\", \"layout\": {\"split\": \"rows\", \"panes\": [\n" +
		" {\"dir\": \"api\", \"agent\": \"claude\"},\n" +
		" {\"dir\": \"nope\"},\n" +
		" {\"dir\": \"api\", \"agent\": \"nobody\"}]}}]}"
	f, err := Parse("hv.json", filepath.Join(dir, "hv.json"), []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	err = Check(context.Background(), "hv.json", f, resolver)
	if err == nil {
		t.Fatal("Check passed")
	}
	for _, w := range []string{"hv.json:3:10", "panes[1].dir", "does not exist", "hv.json:4:26", "panes[2].agent", "no agent called nobody"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%q does not contain %q", err, w)
		}
	}
	if got := f.Sessions[0].Panes()[0].Argv; strings.Join(got, " ") != "claude" {
		t.Errorf("Argv = %v", got)
	}
}

func TestCheckRefusesAWorktreeOutsideGit(t *testing.T) {
	dir := t.TempDir()
	f, err := Parse("hv.json", filepath.Join(dir, "hv.json"), []byte(`{"sessions": [{"name": "a", "layout": {"worktree": "x"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(context.Background(), "hv.json", f, resolver); err == nil || !strings.Contains(err.Error(), "layout.worktree") {
		t.Fatalf("Check = %v", err)
	}
}

// The plan is what makes hv up idempotent: a session this file started is
// left alone, one somebody else started under the name is left alone and
// marked as not the file's, and an agent already running in a folder is
// not started there a second time.
func TestPlan(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"api", "web", "docs", "tools"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := `{"sessions": [
		{"name": "api", "layout": {"dir": "api"}},
		{"name": "web", "layout": {"dir": "web"}},
		{"name": "docs", "layout": {"dir": "docs"}},
		{"name": "tools", "layout": {"dir": "tools", "command": ["sh"]}},
		{"name": "fresh", "layout": {"dir": "api", "agent": "codex"}}
	]}`
	path := filepath.Join(dir, "hv.json")
	f, err := Parse("hv.json", path, []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(context.Background(), "hv.json", f, resolver); err != nil {
		t.Fatal(err)
	}
	origin := Origin(path)
	live := []daemon.SessionInfo{
		{ID: "s1", Name: "api", Origin: origin, Panes: []daemon.PaneInfo{{CWD: filepath.Join(dir, "api"), Command: []string{"claude"}}}},
		{ID: "s2", Name: "web", Panes: []daemon.PaneInfo{{CWD: filepath.Join(dir, "web"), Command: []string{"claude"}}}},
		{ID: "s3", Name: "by-hand", Panes: []daemon.PaneInfo{{CWD: filepath.Join(dir, "docs"), Command: []string{"claude", "--continue"}}}},
		{ID: "s4", Name: "shell", Panes: []daemon.PaneInfo{{CWD: filepath.Join(dir, "tools"), Command: []string{"sh"}}}},
	}
	got := Plan(f, origin, live)
	want := []Action{Running, Taken, Duplicate, Start, Start}
	for i, p := range got {
		if p.Action != want[i] {
			t.Errorf("%s: action %d (%s), want %d", p.Session.Name, p.Action, p.Why, want[i])
		}
	}
	if got[2].ID != "s3" || !strings.Contains(got[2].Why, "by-hand") {
		t.Errorf("duplicate = %+v", got[2])
	}
	if own := Owned(origin, live); len(own) != 1 || own[0].ID != "s1" {
		t.Errorf("Owned = %+v, want only s1", own)
	}
	if own := Owned("", live); len(own) != 0 {
		t.Errorf("an empty origin owns %d sessions; it must own none", len(own))
	}
}

func TestFindWalksUp(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(sub); err == nil {
		t.Fatal("found a file that is not there")
	}
	if err := os.WriteFile(filepath.Join(dir, DefaultName), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Find(sub)
	if err != nil || got != filepath.Join(dir, DefaultName) {
		t.Fatalf("Find = %q, %v", got, err)
	}
}

// What -init writes parses, and describes what was running: the split,
// its ratio, the focus and the folders relative to the file.
func TestStarterRoundTrips(t *testing.T) {
	dir := t.TempDir()
	api := filepath.Join(dir, "api")
	tree := &layout.WorkspaceDoc{Name: "t", Focus: "p2", Root: &layout.NodeDoc{ID: "n", Orient: layout.Rows, Ratio: 0.7,
		A: &layout.NodeDoc{ID: "p1"}, B: &layout.NodeDoc{ID: "p2"}}}
	entries := []roster.Entry{
		{Name: "api", Layout: tree, Panes: []roster.Pane{
			{ID: "p1", Dir: api, Command: []string{"claude", "--resume", "abc"}},
			{ID: "p2", Dir: dir, Command: []string{"go", "test", "./..."}},
		}},
		{Name: "solo", Dir: dir, Command: []string{"codex"}},
	}
	data, err := Starter(dir, entries)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse("hv.json", filepath.Join(dir, "hv.json"), data)
	if err != nil {
		t.Fatalf("the starter does not parse: %v\n%s", err, data)
	}
	s := f.Sessions[0]
	if s.Root.Split != layout.Rows || s.Root.Ratio != 0.7 {
		t.Fatalf("root = %+v\n%s", s.Root, data)
	}
	p := s.Panes()
	if p[0].Agent != "claude" || p[0].Dir != "api" || p[1].Command[0] != "go" || !p[1].Focus {
		t.Fatalf("panes = %+v, %+v\n%s", p[0], p[1], data)
	}
	if strings.Contains(string(data), "--resume") {
		t.Fatalf("the starter repeats a resume command:\n%s", data)
	}
	if solo := f.Sessions[1].Panes(); len(solo) != 1 || solo[0].Agent != "codex" || solo[0].Focus {
		t.Fatalf("solo = %+v", solo)
	}
}
