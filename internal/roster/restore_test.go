package roster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// idleRunner is a pane with no process: it runs until closed.
type idleRunner struct {
	backend pane.PaneBackend
	once    sync.Once
	exited  chan struct{}
}

func (r *idleRunner) Backend() pane.PaneBackend   { return r.backend }
func (r *idleRunner) Resize(c, rows int) error    { return r.backend.Resize(c, rows) }
func (r *idleRunner) Write(b []byte) (int, error) { return len(b), nil }
func (r *idleRunner) Close() error                { r.once.Do(func() { close(r.exited) }); return nil }
func (r *idleRunner) Exited() <-chan struct{}     { return r.exited }
func (r *idleRunner) ExitErr() error              { return nil }
func (r *idleRunner) ExitCode() int               { return -1 }
func (r *idleRunner) Pid() int                    { return 0 }

// fakeMux is a session Manager whose panes run nothing. A pane started in a
// folder named in fail does not start.
func fakeMux(t *testing.T, fail ...string) *session.Mux {
	t.Helper()
	m := session.NewWithOptions(session.Options{
		NewBackend: func(cols, rows, _ int) pane.PaneBackend { return pane.NewFake(cols, rows) },
		Start: func(cfg pane.Config) (session.Runner, error) {
			for _, f := range fail {
				if cfg.Dir == f {
					return nil, fmt.Errorf("cannot start %s here", cfg.Command)
				}
			}
			return &idleRunner{backend: cfg.Backend, exited: make(chan struct{})}, nil
		},
	})
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// treeOf is a session's live tree, leaves named by the folder their pane runs
// in and split ids left out, so two separately built sessions compare.
func treeOf(t *testing.T, m session.Manager, id session.ID) (string, session.Info) {
	t.Helper()
	in, err := m.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var wd layout.WorkspaceDoc
	if err := json.Unmarshal(in.Layout, &wd); err != nil {
		t.Fatal(err)
	}
	dirs := map[layout.ID]string{}
	for _, p := range in.Panes {
		dirs[p.ID] = filepath.Base(p.Dir)
	}
	var render func(n *layout.NodeDoc) string
	render = func(n *layout.NodeDoc) string {
		if n.A == nil {
			s := dirs[n.ID]
			if n.ID == in.Focused {
				s += "*"
			}
			if n.ID == in.Zoomed {
				s += "^"
			}
			return s
		}
		return fmt.Sprintf("%d:%.2f(%s,%s)", n.Orient, n.Ratio, render(n.A), render(n.B))
	}
	return render(wd.Root), in
}

// split builds the session a user made by hand: a on the left with its
// divider dragged to 30%, and on the right b over c|d.
func split(t *testing.T, m session.Manager, root string) session.ID {
	t.Helper()
	tree := layout.WorkspaceDoc{
		Focus: "c",
		Root: &layout.NodeDoc{ID: "@1", Orient: layout.Columns, Ratio: 0.3,
			A: &layout.NodeDoc{ID: "a"},
			B: &layout.NodeDoc{ID: "@2", Orient: layout.Rows, Ratio: 0.7,
				A: &layout.NodeDoc{ID: "b"},
				B: &layout.NodeDoc{ID: "@3", Orient: layout.Columns, Ratio: 0.6,
					A: &layout.NodeDoc{ID: "c"},
					B: &layout.NodeDoc{ID: "d"},
				},
			},
		},
	}
	plan := func(_ context.Context, leaf layout.ID) (session.LeafStart, error) {
		dir := filepath.Join(root, string(leaf))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return session.LeafStart{}, err
		}
		return session.LeafStart{Pane: session.PaneSpec{Command: []string{"sleep", string(leaf)}, Dir: dir}}, nil
	}
	b, err := session.Build(context.Background(), m, session.BuildSpec{Name: "alpha", Cols: 120, Rows: 40, Tree: tree}, plan, 0)
	if err != nil || b.Layout != nil {
		t.Fatalf("build: %v, %v", err, b.Layout)
	}
	return b.ID
}

// TestASplitSessionComesBackWhole is #72: a session with nested splits and a
// dragged divider is recorded, survives the roster's trip through a daemon
// restart, and comes back with every pane in the same tree, ratios, focus
// and size included.
func TestASplitSessionComesBackWhole(t *testing.T) {
	t.Setenv(DirEnv, t.TempDir())
	t.Setenv(daemon.InstanceEnv, "")
	root := t.TempDir()
	before := fakeMux(t)
	id := split(t, before, root)
	want, _ := treeOf(t, before, id)

	list, err := before.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(FromSessions(list)); err != nil {
		t.Fatal(err)
	}
	if _, err := Rotate(); err != nil {
		t.Fatal(err)
	}
	lost := Lost()
	if len(lost) != 1 {
		t.Fatalf("lost %+v", lost)
	}
	e := lost[0]
	if len(e.Panes) != 4 || e.Layout == nil {
		t.Fatalf("the roster kept %d panes and layout %v", len(e.Panes), e.Layout)
	}
	if e.Cols != 120 || e.Rows != 40 {
		t.Fatalf("the roster kept the session's size as %dx%d, want 120x40", e.Cols, e.Rows)
	}
	if e.Dir != e.Panes[0].Dir || !reflect.DeepEqual(e.Command, e.Panes[0].Command) {
		t.Fatalf("the entry's own fields are not its first pane: %+v", e)
	}

	after := fakeMux(t)
	var batch RestoreBatch
	res := batch.BringSession(context.Background(), e, after, 80, 24)
	if res.Count(Back) != 4 || res.Layout != nil || res.Partial() != "" {
		t.Fatalf("restore: %+v", res)
	}
	list, _ = after.List(context.Background())
	if len(list) != 1 {
		t.Fatalf("%d sessions after restore", len(list))
	}
	got, in := treeOf(t, after, list[0].ID)
	if got != want {
		t.Fatalf("came back as %s, want %s", got, want)
	}
	if in.Name != "alpha" {
		t.Fatalf("name %q", in.Name)
	}
}

// TestZoomComesBack: a zoomed pane is still the zoomed one after a restore.
func TestZoomComesBack(t *testing.T) {
	root := t.TempDir()
	before := fakeMux(t)
	id := split(t, before, root)
	in, _ := before.Get(context.Background(), id)
	if err := before.Zoom(context.Background(), id, in.Panes[1].ID, true); err != nil {
		t.Fatal(err)
	}
	want, _ := treeOf(t, before, id)
	list, _ := before.List(context.Background())
	e := FromSessions(list)[0]
	if e.Cols != 120 || e.Rows != 40 {
		t.Fatalf("a zoomed session's size is %dx%d, want 120x40", e.Cols, e.Rows)
	}
	after := fakeMux(t)
	var batch RestoreBatch
	if res := batch.BringSession(context.Background(), e, after, 80, 24); res.Count(Back) != 4 || res.Layout != nil {
		t.Fatalf("restore: %+v", res)
	}
	list, _ = after.List(context.Background())
	if got, _ := treeOf(t, after, list[0].ID); got != want || !strings.Contains(got, "^") {
		t.Fatalf("came back as %s, want %s", got, want)
	}
}

// TestRestoreReportsEveryPaneItCouldNotBringBack is #68: a split session
// that cannot come back whole says which panes are missing and why, and the
// rest come back in the places they had.
func TestRestoreReportsEveryPaneItCouldNotBringBack(t *testing.T) {
	root := t.TempDir()
	before := fakeMux(t)
	split(t, before, root)
	list, _ := before.List(context.Background())
	e := FromSessions(list)[0]

	// b's folder is deleted; c's agent will not start.
	if err := os.RemoveAll(filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	after := fakeMux(t, filepath.Join(root, "c"))
	var batch RestoreBatch
	res := batch.BringSession(context.Background(), e, after, 80, 24)

	if got, want := res.Partial(), "alpha: 2 of 4 panes back"; got != want {
		t.Fatalf("Partial = %q, want %q", got, want)
	}
	byLabel := map[string]PaneResult{}
	for _, p := range res.Panes {
		byLabel[p.Label] = p
	}
	if p := byLabel["alpha pane 2 (b)"]; p.Outcome != Gone || !strings.Contains(p.String(), "is gone") {
		t.Fatalf("pane b: %+v (%s)", p, p)
	}
	if p := byLabel["alpha pane 3 (c)"]; p.Outcome != Failed || p.Err == nil || !strings.Contains(p.String(), "cannot start sleep here") {
		t.Fatalf("pane c: %+v (%s)", p, p)
	}
	for _, l := range []string{"alpha pane 1 (a)", "alpha pane 4 (d)"} {
		if p := byLabel[l]; p.Outcome != Back {
			t.Fatalf("%s: %+v", l, p)
		}
	}
	if res.Count(Failed) != 1 || res.Count(Gone) != 1 || res.Count(Back) != 2 {
		t.Fatalf("counts: %+v", res)
	}
	list, _ = after.List(context.Background())
	// b and c are gone, so their splits closed up: a beside d, at a's ratio.
	// The focus was on c; it stays on the last pane started.
	if got, want := func() string { s, _ := treeOf(t, after, list[0].ID); return s }(), "1:0.30(a,d*)"; got != want {
		t.Fatalf("came back as %s, want %s", got, want)
	}
}

// TestOldRostersStillRestore: roster files from v0.1.x and v0.2.0 (the format
// this build replaced) load, and restore each agent as one pane, as they did.
func TestOldRostersStillRestore(t *testing.T) {
	cases := []struct {
		file string
		want []Entry
	}{
		{"roster-v0.1.json", []Entry{{Name: "api", Dir: "DIR/api", Command: []string{"claude"}}}},
		{"roster-v0.2.json", []Entry{
			{Name: "api", Dir: "DIR/api", Command: []string{"claude", "--dangerously-skip-permissions"}, PID: 4242, Started: 1766223000, Cols: 110, Rows: 32},
			{Name: "web", Dir: "DIR/web", Command: []string{"bash"}, Cols: 60, Rows: 40},
		}},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			d := t.TempDir()
			t.Setenv(DirEnv, d)
			t.Setenv(daemon.InstanceEnv, "")
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			// Nothing waits on a pid from the fixture.
			prev := processStart
			processStart = func(int) (int64, bool) { return 0, false }
			t.Cleanup(func() { processStart = prev })

			work := t.TempDir()
			raw, err := os.ReadFile(filepath.Join("testdata", c.file))
			if err != nil {
				t.Fatal(err)
			}
			raw = []byte(strings.ReplaceAll(string(raw), "DIR", filepath.ToSlash(work)))
			if err := os.WriteFile(filepath.Join(d, "roster-lost.json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			for i := range c.want {
				c.want[i].Dir = strings.ReplaceAll(c.want[i].Dir, "DIR", filepath.ToSlash(work))
				if err := os.MkdirAll(c.want[i].Dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			lost := Lost()
			if !reflect.DeepEqual(lost, c.want) {
				t.Fatalf("Lost = %+v, want %+v", lost, c.want)
			}
			m := fakeMux(t)
			var batch RestoreBatch
			for _, e := range lost {
				res := batch.BringSession(context.Background(), e, m, 100, 30)
				if len(res.Panes) != 1 || res.Count(Back) != 1 || res.Partial() != "" || res.Panes[0].Label != e.Name {
					t.Fatalf("%s: %+v", e.Name, res)
				}
				if !reflect.DeepEqual(res.Panes[0].Command, e.Command) {
					t.Fatalf("%s runs %v, want %v", e.Name, res.Panes[0].Command, e.Command)
				}
			}
			list, _ := m.List(context.Background())
			if len(list) != len(c.want) {
				t.Fatalf("%d sessions, want %d", len(list), len(c.want))
			}
			for i, in := range list {
				wc, wr := c.want[i].Size(100, 30)
				if len(in.Panes) != 1 || in.Panes[0].Cols != wc || in.Panes[0].Rows != wr || in.Panes[0].Dir != c.want[i].Dir {
					t.Fatalf("session %s: %+v, want one pane at %dx%d", in.Name, in.Panes, wc, wr)
				}
			}
		})
	}
}

// TestTheRosterFileHasAVersion: what this build writes says which format it is.
func TestTheRosterFileHasAVersion(t *testing.T) {
	d := t.TempDir()
	t.Setenv(DirEnv, d)
	t.Setenv(daemon.InstanceEnv, "")
	if err := Save([]Entry{{Name: "x", Dir: "/x", Command: []string{"bash"}}}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(d, "roster.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.Version != FileVersion {
		t.Fatalf("version %d (%v), want %d", f.Version, err, FileVersion)
	}
}

// TestFromDaemonKeepsTheLayout: the list `hv restart` saves from comes over
// the wire, where the tree is inside SessionLayout. An exited pane is left out
// of the recorded layout but still counts toward the session's size.
func TestFromDaemonKeepsTheLayout(t *testing.T) {
	tree, _ := json.Marshal(layout.WorkspaceDoc{Name: "tree", Focus: "s.p3",
		Root: &layout.NodeDoc{ID: "@1", Orient: layout.Columns, Ratio: 0.25,
			A: &layout.NodeDoc{ID: "s.p1"},
			B: &layout.NodeDoc{ID: "@2", Orient: layout.Rows, Ratio: 0.5,
				A: &layout.NodeDoc{ID: "s.p2"},
				B: &layout.NodeDoc{ID: "s.p3"},
			},
		}})
	raw, _ := json.Marshal(daemon.SessionLayout{Tree: tree})
	got := FromDaemon([]daemon.SessionInfo{{ID: "s", Name: "alpha", CWD: "/s", Focused: "s.p3", Layout: raw, Panes: []daemon.PaneInfo{
		{ID: "s.p1", Command: []string{"claude"}, CWD: "/a", Cols: 30, Rows: 40},
		{ID: "s.p2", Command: []string{"bash"}, Cols: 90, Rows: 20, Exited: true},
		{ID: "s.p3", Command: []string{"codex"}, CWD: "/c", Cols: 90, Rows: 20},
	}}})
	want := []Entry{{
		Name: "alpha", Dir: "/a", Command: []string{"claude"}, Cols: 120, Rows: 40,
		Panes: []Pane{
			{ID: "s.p1", Dir: "/a", Command: []string{"claude"}, Cols: 30, Rows: 40},
			{ID: "s.p3", Dir: "/c", Command: []string{"codex"}, Cols: 90, Rows: 20},
		},
		Layout: &layout.WorkspaceDoc{Name: "tree", Focus: "s.p3",
			Root: &layout.NodeDoc{ID: "@1", Orient: layout.Columns, Ratio: 0.25,
				A: &layout.NodeDoc{ID: "s.p1"}, B: &layout.NodeDoc{ID: "s.p3"}}},
	}}
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", " ")
		w, _ := json.MarshalIndent(want, "", " ")
		t.Fatalf("FromDaemon =\n%s\nwant\n%s", g, w)
	}
}

// TestTreeMakesRoomForEveryPane: a layout that does not hold together, or
// does not name a pane, still brings every pane back.
func TestTreeMakesRoomForEveryPane(t *testing.T) {
	e := Entry{Name: "x", Panes: []Pane{{ID: "p1"}, {ID: "p2"}, {ID: "p3"}},
		Layout: &layout.WorkspaceDoc{Focus: "p9", Root: &layout.NodeDoc{ID: "@1", Orient: layout.Rows, Ratio: 0.4,
			A: &layout.NodeDoc{ID: "p1"}, B: &layout.NodeDoc{ID: "p9"}}}}
	tree := e.Tree()
	if got := tree.Root.Leaves(); !reflect.DeepEqual(got, []layout.ID{"p1", "p2", "p3"}) {
		t.Fatalf("leaves %v", got)
	}
	if tree.Focus != "" {
		t.Fatalf("focus on a pane that is not there: %q", tree.Focus)
	}
	broken := e
	broken.Layout = &layout.WorkspaceDoc{Root: &layout.NodeDoc{ID: "@1", Orient: layout.Rows, A: &layout.NodeDoc{ID: "p1"}}}
	if got := broken.Tree().Root.Leaves(); !reflect.DeepEqual(got, []layout.ID{"p1", "p2", "p3"}) {
		t.Fatalf("leaves from a broken layout %v", got)
	}
	if _, err := layout.FromDoc(layout.Document{Version: layout.Version, Workspaces: []layout.WorkspaceDoc{func() layout.WorkspaceDoc { w := e.Tree(); w.Name = "t"; return w }()}}); err != nil {
		t.Fatalf("the tree is not a valid layout: %v", err)
	}
}
