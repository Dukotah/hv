package fleet

import (
	"context"
	"errors"
	"os/exec"
	"testing"
)

func TestParseTmuxPanes(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []tmuxPane
		wantErr bool
	}{{
		name: "two panes",
		in:   "1234 main:0.0\n5678 work:1.2\n",
		want: []tmuxPane{{1234, "main:0.0"}, {5678, "work:1.2"}},
	}, {
		name: "session names may hold spaces after the target starts",
		in:   "42 my session:0.0\n",
		want: []tmuxPane{{42, "my session:0.0"}},
	}, {
		name:    "a bad line is reported and the rest survive",
		in:      "notapid main:0.0\n7 main:0.1\n",
		want:    []tmuxPane{{7, "main:0.1"}},
		wantErr: true,
	}, {
		name:    "a line with no target is reported",
		in:      "7\n",
		wantErr: true,
	}, {
		name: "empty output is no panes",
		in:   "\n\n",
		want: nil,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTmuxPanes([]byte(tt.in))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("pane %d: got %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestTmuxNoServer is the case on this machine today: no tmux server running.
// It must be silent, not an error, or every non-tmux user sees a red banner.
func TestTmuxNoServer(t *testing.T) {
	cases := []struct {
		name string
		out  string
		err  error
	}{
		{name: "no server running", out: "no server running on /tmp/tmux-1000/default\n", err: errors.New("exit status 1")},
		{name: "error connecting", out: "error connecting to /tmp/tmux-1000/default (No such file or directory)\n", err: errors.New("exit status 1")},
		{name: "no sessions", out: "no sessions\n", err: errors.New("exit status 1")},
		{name: "tmux not installed", err: exec.ErrNotFound},
		{name: "silent success with no panes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tm := &Tmux{Run: func(context.Context) ([]byte, error) { return []byte(tc.out), tc.err }}
			got, err := tm.Targets(context.Background())
			if err != nil {
				t.Fatalf("no tmux server must not be an error, got %v", err)
			}
			if len(got) != 0 {
				t.Fatalf("got %v, want no mappings", got)
			}
		})
	}
}

// TestTmuxNoServerLive runs the real tmux binary. No server is running on this
// machine, and tmux may not be installed at all; either way, no error.
func TestTmuxNoServerLive(t *testing.T) {
	tm := &Tmux{}
	got, err := tm.Targets(context.Background())
	if err != nil {
		t.Fatalf("live tmux probe errored: %v", err)
	}
	t.Logf("live tmux targets: %v", got)
}

func TestTmuxTargets(t *testing.T) {
	tm := &Tmux{
		Run: func(context.Context) ([]byte, error) {
			return []byte("100 main:0.0\n200 work:1.1\n"), nil
		},
		Descendants: func(_ context.Context, pid int) ([]int, error) {
			switch pid {
			case 100:
				return []int{101, 102}, nil // shell -> node -> claude
			case 200:
				return []int{201}, nil
			}
			return nil, nil
		},
	}
	got, err := tm.Targets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{100: "main:0.0", 101: "main:0.0", 102: "main:0.0", 200: "work:1.1", 201: "work:1.1"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for pid, target := range want {
		if got[pid] != target {
			t.Errorf("pid %d: got %q, want %q", pid, got[pid], target)
		}
	}
}

func TestTmuxAnnotate(t *testing.T) {
	tm := &Tmux{
		Run:         func(context.Context) ([]byte, error) { return []byte("100 main:0.0\n"), nil },
		Descendants: func(_ context.Context, pid int) ([]int, error) { return []int{102}, nil },
	}
	in := []Session{
		{ID: "pid:102", PID: 102, Kind: KindInteractive},
		{ID: "pid:999", PID: 999, Kind: KindInteractive},
		{ID: "bg1", Kind: KindBackground},
	}
	got, err := tm.Annotate(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].TmuxTarget != "main:0.0" {
		t.Errorf("a pane descendant should be jumpable: %+v", got[0])
	}
	if got[1].TmuxTarget != "" || got[2].TmuxTarget != "" {
		t.Errorf("only sessions inside a pane get a target: %+v", got[1:])
	}
}

func TestTmuxAnnotateKeepsFleetOnFailure(t *testing.T) {
	boom := errors.New("tmux broke")
	tm := &Tmux{Run: func(context.Context) ([]byte, error) { return nil, boom }}
	in := []Session{{ID: "pid:1", PID: 1}}
	got, err := tm.Annotate(context.Background(), in)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("a tmux failure may not cost the fleet: %+v", got)
	}
}

func TestWalkTreeIsDepthBounded(t *testing.T) {
	// A chain 1 -> 2 -> ... -> 20; only maxTreeDepth levels are walked.
	kids := map[int][]int{}
	for i := 1; i < 20; i++ {
		kids[i] = []int{i + 1}
	}
	got := walkTree(kids, 1)
	if len(got) != maxTreeDepth {
		t.Fatalf("walked %d levels, want %d: %v", len(got), maxTreeDepth, got)
	}
}

func TestWalkTreeSurvivesCycle(t *testing.T) {
	kids := map[int][]int{1: {2}, 2: {1, 3}, 3: {2}}
	got := walkTree(kids, 1)
	if len(got) != 2 {
		t.Fatalf("got %v, want 2 descendants", got)
	}
}

// TestTmuxTargetsReadsProcessTableOnce holds the performance contract in
// Targets' doc comment. The previous shape called a per-pid descendant walk
// that re-read all of /proc, so a 12-pane session cost 12 full process-table
// scans on every fleet refresh.
func TestTmuxTargetsReadsProcessTableOnce(t *testing.T) {
	calls := 0
	old := childMapFn
	childMapFn = func(context.Context) (map[int][]int, error) {
		calls++
		return map[int][]int{100: {101}, 101: {102}, 200: {201}, 300: {301}}, nil
	}
	t.Cleanup(func() { childMapFn = old })

	tm := &Tmux{Run: func(context.Context) ([]byte, error) {
		return []byte("100 main:0.0\n200 main:0.1\n300 work:1.0\n"), nil
	}}
	got, err := tm.Targets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("read the process table %d times for 3 panes, want 1", calls)
	}
	want := map[int]string{
		100: "main:0.0", 101: "main:0.0", 102: "main:0.0",
		200: "main:0.1", 201: "main:0.1",
		300: "work:1.0", 301: "work:1.0",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for pid, target := range want {
		if got[pid] != target {
			t.Errorf("pid %d: got %q, want %q", pid, got[pid], target)
		}
	}
}

// TestTmuxTargetsSurvivesProcessTableFailure: the pane processes are still
// mappable when the tree is unreadable, and the error says so.
func TestTmuxTargetsSurvivesProcessTableFailure(t *testing.T) {
	boom := errors.New("proc unreadable")
	old := childMapFn
	childMapFn = func(context.Context) (map[int][]int, error) { return nil, boom }
	t.Cleanup(func() { childMapFn = old })

	tm := &Tmux{Run: func(context.Context) ([]byte, error) { return []byte("100 main:0.0\n"), nil }}
	got, err := tm.Targets(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
	if got[100] != "main:0.0" {
		t.Errorf("a pane's own pid is mappable without the tree: %v", got)
	}
}

// TestTmuxMarkerNeverDiscardsRealPanes: the no-server markers are plain text,
// so they can occur inside a tmux session name. A pane list that parsed must
// never be thrown away because of one.
func TestTmuxMarkerNeverDiscardsRealPanes(t *testing.T) {
	old := childMapFn
	childMapFn = func(context.Context) (map[int][]int, error) { return map[int][]int{}, nil }
	t.Cleanup(func() { childMapFn = old })

	tm := &Tmux{Run: func(context.Context) ([]byte, error) {
		return []byte("100 no sessions:0.0\n"), nil
	}}
	got, err := tm.Targets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got[100] != "no sessions:0.0" {
		t.Fatalf("a pane whose session is named after a marker was dropped: %v", got)
	}
}
