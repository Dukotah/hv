package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/testsock"
	"github.com/Dukotah/hv/internal/worktree"
)

// gitRepo makes a repository with one commit, and points hv at a config file
// and a daemon endpoint of the test's own, so no real daemon is asked.
func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv(config.PathEnv, filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("XDG_RUNTIME_DIR", testsock.Dir(t))
	t.Setenv(daemon.InstanceEnv, "worktree-test-none")
	dir := t.TempDir()
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "hv@example.invalid"},
		{"config", "user.name", "hv test"},
		{"config", "commit.gpgsign", "false"},
		{"commit", "-q", "--allow-empty", "-m", "first"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestWorktreeArgs(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{[]string{"-worktree"}, []string{"-worktree"}},
		{[]string{"-worktree", "api"}, []string{"-worktree=api"}},
		{[]string{"-worktree", "-d"}, []string{"-worktree", "-d"}},
		{[]string{"-d", "--worktree", "api", "-name", "x"}, []string{"-d", "-worktree=api", "-name", "x"}},
		// After --, everything is the command.
		{[]string{"-worktree", "--", "bash"}, []string{"-worktree", "--", "bash"}},
		{[]string{"--", "-worktree", "api"}, []string{"--", "-worktree", "api"}},
	} {
		if got := worktreeArgs(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("worktreeArgs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	fs := newFlagSet("new")
	wt := &worktreeFlag{}
	fs.Var(wt, "worktree", "")
	if err := fs.Parse(worktreeArgs([]string{"-worktree", "api", "--", "bash", "-l"})); err != nil || !wt.on || wt.name != "api" || !slices.Equal(fs.Args(), []string{"bash", "-l"}) {
		t.Errorf("parse = %v, %+v, %q", err, wt, fs.Args())
	}
	if err := fs.Parse([]string{"-worktree=../up"}); err == nil {
		t.Error("-worktree=../up was accepted")
	}
}

func TestNewWorktreeDerivesAFreeName(t *testing.T) {
	repo := gitRepo(t)
	a, err := newWorktree(repo, "", "", "", []string{"/usr/bin/claude"}, false)
	if err != nil || a.Name != "claude" || a.Branch != "hv/claude" {
		t.Fatalf("first = %+v, %v", a, err)
	}
	b, err := newWorktree(repo, "", "", "", []string{"claude"}, false)
	if err != nil || b.Name != "claude-2" {
		t.Fatalf("second = %+v, %v; want claude-2 beside the first", b, err)
	}
	// A name the person gave is never quietly changed.
	if _, err := newWorktree(repo, "claude", "", "", nil, false); err == nil {
		t.Error("an explicit name that is taken was not refused")
	}
}

func TestWorktreeRmRefusesToLoseWork(t *testing.T) {
	repo := gitRepo(t)
	w, err := newWorktree(repo, "api", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "work.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := runWorktreeRm([]string{"-dir", repo, "api"}, &out); code != exitRefused {
		t.Fatalf("rm with uncommitted work = %d, want %d (%s)", code, exitRefused, out.String())
	}
	if code := runWorktreeRm([]string{"-dir", repo, "nope"}, &out); code != exitNotFound {
		t.Errorf("rm of an unknown name = %d, want %d", code, exitNotFound)
	}
	out.Reset()
	if code := runWorktreeLs([]string{"-dir", repo, "-json"}, &out); code != exitOK {
		t.Fatalf("ls = %d", code)
	}
	var docs []worktreeDoc
	if err := json.Unmarshal(out.Bytes(), &docs); err != nil || len(docs) != 1 || docs[0].Changes == nil || docs[0].Changes.Dirty != 1 {
		t.Fatalf("ls -json = %s, %v", out.String(), err)
	}
	out.Reset()
	if code := runWorktreeRm([]string{"-dir", repo, "-force", "api"}, &out); code != exitOK {
		t.Fatalf("rm -force = %d (%s)", code, out.String())
	}
	if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
		t.Errorf("rm -force left %s: %v", w.Path, err)
	}
	if !strings.Contains(out.String(), "deleted branch hv/api") {
		t.Errorf("rm said %q; the branch held no commits, so it should be gone", out.String())
	}
}

func TestOverseerMayRemoveOnlyItsWorktrees(t *testing.T) {
	repo := gitRepo(t)
	ctx := context.Background()
	if _, _, err := worktree.Create(ctx, repo, worktree.CreateOptions{Name: "persons"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := worktree.Create(ctx, repo, worktree.CreateOptions{Name: "its", By: worktree.ByOverseer}); err != nil {
		t.Fatal(err)
	}
	args := func(name string) json.RawMessage {
		b, _ := json.Marshal(map[string]string{"dir": repo, "name": name})
		return b
	}
	if err := overseerMayTouch(ctx, "remove_worktree", args("persons")); err == nil {
		t.Error("the overseer may remove a worktree the person made")
	}
	if err := overseerMayTouch(ctx, "remove_worktree", args("its")); err != nil {
		t.Errorf("the overseer may not remove its own worktree: %v", err)
	}
	if err := overseerMayTouch(ctx, "remove_worktree", args("missing")); err == nil {
		t.Error("an unknown worktree was not refused")
	}
}

// Restore brings an agent back in its worktree: the roster records the pane's
// directory, which is the worktree, and restore starts it there again.
func TestRosterKeepsTheWorktree(t *testing.T) {
	repo := gitRepo(t)
	w, err := newWorktree(repo, "api", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	got := roster.FromDaemon([]daemon.SessionInfo{{
		ID: "s1", Name: "api", CWD: w.Path,
		Panes: []daemon.PaneInfo{{ID: "p1", CWD: w.Path, Command: []string{"claude"}, PID: 1}},
	}})
	if len(got) != 1 || got[0].Dir != w.Path || !isDir(got[0].Dir) {
		t.Fatalf("roster = %+v; want the agent recorded in %s", got, w.Path)
	}
	if wt, ok := worktree.Of(got[0].Dir); !ok || wt.Branch != "hv/api" {
		t.Errorf("the restored directory is not the worktree: %+v, %v", wt, ok)
	}
}
