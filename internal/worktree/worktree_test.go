package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// repo makes a git repository with one commit in a temp dir, or skips.
func repo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	// Resolve symlinks (macOS /var -> /private/var) so paths compare.
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	run(t, dir, "init", "-q", "-b", "main")
	run(t, dir, "config", "user.email", "hv@example.invalid")
	run(t, dir, "config", "user.name", "hv test")
	run(t, dir, "config", "commit.gpgsign", "false")
	write(t, filepath.Join(dir, "README"), "hello\n")
	run(t, dir, "add", "README")
	run(t, dir, "commit", "-q", "-m", "first")
	return dir
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestListOutsideARepository is #109: `hv worktree ls` outside a repository
// printed git's raw "fatal: not a git repository ...".
func TestListOutsideARepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	_, err := List(context.Background(), dir)
	if !errors.Is(err, ErrNotRepo) {
		t.Fatalf("List outside a repository = %v, want ErrNotRepo", err)
	}
	if strings.Contains(err.Error(), "fatal:") {
		t.Fatalf("the error still carries git's raw text: %v", err)
	}
}

func TestCreateMarksExcludesAndIsFound(t *testing.T) {
	ctx := context.Background()
	root := repo(t)
	w, created, err := Create(ctx, root, CreateOptions{Name: "api"})
	if err != nil || !created {
		t.Fatalf("Create = %+v, %v, %v", w, created, err)
	}
	want := filepath.Join(root, ".hv", "worktrees", "api")
	if !sameDir(w.Path, want) || w.Branch != "hv/api" || w.By != ByUser || !sameDir(w.Repo, root) {
		t.Fatalf("Create made %+v; want hv/api at %s", w, want)
	}
	if _, err := os.Stat(filepath.Join(w.Path, "README")); err != nil {
		t.Errorf("the worktree is not a checkout: %v", err)
	}
	// The main checkout does not see it, and .gitignore was never written.
	if st := run(t, root, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Errorf("main checkout status = %q; the worktree dir should be excluded", st)
	}
	if _, err := os.Stat(filepath.Join(root, ".gitignore")); !os.IsNotExist(err) {
		t.Errorf(".gitignore was touched: %v", err)
	}
	ex, _ := os.ReadFile(filepath.Join(root, ".git", "info", "exclude"))
	if strings.Count(string(ex), "/.hv/worktrees/") != 1 {
		t.Errorf("info/exclude = %q; want the worktree dir once", ex)
	}
	// A second one does not add the line again.
	if _, _, err := Create(ctx, root, CreateOptions{Name: "web"}); err != nil {
		t.Fatal(err)
	}
	ex, _ = os.ReadFile(filepath.Join(root, ".git", "info", "exclude"))
	if strings.Count(string(ex), "/.hv/worktrees/") != 1 {
		t.Errorf("info/exclude = %q after a second worktree; want the line once", ex)
	}

	// Of finds it from anywhere inside, and only reads files.
	sub := filepath.Join(w.Path, "deep", "er")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := Of(sub); !ok || got.Name != "api" || got.Branch != "hv/api" {
		t.Errorf("Of(%s) = %+v, %v", sub, got, ok)
	}
	if _, ok := Of(root); ok {
		t.Error("Of(main checkout) claimed a worktree")
	}

	// Starting again from inside a worktree puts the new one next to it, not in it.
	inner, _, err := Create(ctx, w.Path, CreateOptions{Name: "nested"})
	if err != nil || !sameDir(filepath.Dir(inner.Path), filepath.Dir(w.Path)) {
		t.Errorf("Create from inside a worktree = %+v, %v; want a sibling", inner, err)
	}
}

func TestCreateRefusesToReuse(t *testing.T) {
	ctx := context.Background()
	root := repo(t)
	if _, _, err := Create(ctx, root, CreateOptions{Name: "api"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Create(ctx, root, CreateOptions{Name: "api"}); !errors.Is(err, ErrExists) {
		t.Errorf("second Create(api) = %v; want ErrExists", err)
	}
	// An existing branch hv did not make a worktree for: refused too.
	run(t, root, "branch", "hv/old")
	if _, _, err := Create(ctx, root, CreateOptions{Name: "old"}); !errors.Is(err, ErrExists) {
		t.Errorf("Create on an existing branch = %v; want ErrExists", err)
	}
	// Reuse: the existing worktree, and the existing branch checked out.
	w, created, err := Create(ctx, root, CreateOptions{Name: "api", Reuse: true})
	if err != nil || created || w.Name != "api" {
		t.Errorf("Create(api, Reuse) = %+v, %v, %v; want the existing one", w, created, err)
	}
	w, created, err = Create(ctx, root, CreateOptions{Name: "old", Reuse: true})
	if err != nil || !created || w.Branch != "hv/old" {
		t.Errorf("Create(old, Reuse) = %+v, %v, %v; want hv/old checked out", w, created, err)
	}
	// A directory hv did not make is never used, even with Reuse.
	foreign := Location(root, "", "foreign")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Create(ctx, root, CreateOptions{Name: "foreign", Reuse: true}); !errors.Is(err, ErrRefused) {
		t.Errorf("Create(foreign, Reuse) = %v; want ErrRefused", err)
	}
	// Unique picks the next free name instead.
	w, _, err = Create(ctx, root, CreateOptions{Name: "api", Unique: true})
	if err != nil || w.Name != "api-2" || w.Branch != "hv/api-2" {
		t.Errorf("Create(api, Unique) = %+v, %v; want api-2", w, err)
	}
	if err := ValidName("../x"); err == nil {
		t.Error("ValidName(../x) passed")
	}
}

func TestRemoveRefusesToLoseWork(t *testing.T) {
	ctx := context.Background()
	root := repo(t)
	w, _, err := Create(ctx, root, CreateOptions{Name: "api"})
	if err != nil {
		t.Fatal(err)
	}

	// Uncommitted: refused.
	write(t, filepath.Join(w.Path, "new.txt"), "work\n")
	if _, err := Remove(ctx, root, "api", RemoveOptions{}); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("Remove with an untracked file = %v; want ErrUnsafe", err)
	}
	// Committed but on no other branch: still refused.
	run(t, w.Path, "add", "new.txt")
	run(t, w.Path, "commit", "-q", "-m", "work")
	r, err := Remove(ctx, root, "api", RemoveOptions{})
	if !errors.Is(err, ErrUnsafe) || r.Changes.Unmerged != 1 || r.Changes.Dirty != 0 {
		t.Fatalf("Remove with an unmerged commit = %+v, %v; want ErrUnsafe, 1 unmerged", r, err)
	}
	// Merged into main: removed, branch and all.
	run(t, root, "merge", "-q", "--ff-only", "hv/api")
	r, err = Remove(ctx, root, "api", RemoveOptions{})
	if err != nil || !r.BranchDeleted {
		t.Fatalf("Remove after merge = %+v, %v", r, err)
	}
	if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
		t.Errorf("worktree dir still there: %v", err)
	}
	if _, err := git(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/hv/api"); err == nil {
		t.Error("branch hv/api survived a safe remove")
	}

	// -force with unmerged commits removes the worktree and keeps the branch.
	w, _, _ = Create(ctx, root, CreateOptions{Name: "spike"})
	write(t, filepath.Join(w.Path, "s.txt"), "x\n")
	run(t, w.Path, "add", "s.txt")
	run(t, w.Path, "commit", "-q", "-m", "spike")
	write(t, filepath.Join(w.Path, "dirty.txt"), "x\n")
	r, err = Remove(ctx, root, "spike", RemoveOptions{Force: true})
	if err != nil || r.BranchDeleted || r.BranchKept == "" {
		t.Fatalf("forced Remove = %+v, %v; want the branch kept", r, err)
	}
	if _, err := git(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/hv/spike"); err != nil {
		t.Error("forced remove deleted a branch with unmerged commits")
	}
}

func TestRemoveNeverTouchesForeignWorktrees(t *testing.T) {
	ctx := context.Background()
	root := repo(t)
	// A worktree the person made themselves, without hv.
	theirs := filepath.Join(t.TempDir(), "theirs")
	run(t, root, "worktree", "add", "-q", "-b", "mine", theirs)
	list, err := List(ctx, root)
	if err != nil || len(list) != 0 {
		t.Fatalf("List = %+v, %v; want none (it is not hv's)", list, err)
	}
	if _, err := Remove(ctx, root, "theirs", RemoveOptions{Force: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Remove(theirs) = %v; want ErrNotFound", err)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Errorf("their worktree was touched: %v", err)
	}

	// OnlyBy: the overseer may remove only what it made.
	if _, _, err := Create(ctx, root, CreateOptions{Name: "persons"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Create(ctx, root, CreateOptions{Name: "ovs", By: ByOverseer}); err != nil {
		t.Fatal(err)
	}
	if _, err := Remove(ctx, root, "persons", RemoveOptions{OnlyBy: ByOverseer}); !errors.Is(err, ErrRefused) {
		t.Errorf("overseer removing the person's worktree = %v; want ErrRefused", err)
	}
	if _, err := Remove(ctx, root, "ovs", RemoveOptions{OnlyBy: ByOverseer}); err != nil {
		t.Errorf("overseer removing its own worktree = %v", err)
	}
}

func TestLocation(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "src", "app")
	if got, want := Location(root, "", "a"), filepath.Join(root, ".hv", "worktrees", "a"); got != want {
		t.Errorf("default = %s, want %s", got, want)
	}
	if got, want := Location(root, "wt", "a"), filepath.Join(root, "wt", "a"); got != want {
		t.Errorf("relative = %s, want %s", got, want)
	}
	abs := filepath.Join(t.TempDir(), "trees")
	if got, want := Location(root, abs, "a"), filepath.Join(abs, "app", "a"); got != want {
		t.Errorf("absolute = %s, want %s", got, want)
	}
}

func TestOutsideLocationIsNotExcluded(t *testing.T) {
	ctx := context.Background()
	root := repo(t)
	elsewhere := t.TempDir()
	if d, err := filepath.EvalSymlinks(elsewhere); err == nil {
		elsewhere = d
	}
	w, _, err := Create(ctx, root, CreateOptions{Name: "out", Dir: elsewhere})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w.Path, elsewhere) {
		t.Errorf("worktree at %s, want under %s", w.Path, elsewhere)
	}
	ex, _ := os.ReadFile(filepath.Join(root, ".git", "info", "exclude"))
	if strings.Contains(string(ex), "hv:") {
		t.Errorf("info/exclude changed for a worktree outside the repo: %q", ex)
	}
}
