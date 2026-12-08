package projects

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mkRepo(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	git := filepath.Join(dir, ".git")
	if err := os.MkdirAll(git, 0o755); err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(git, "HEAD")
	if err := os.WriteFile(head, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	for _, p := range []string{head, git, dir} {
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFindListsReposNewestFirstAndNothingElse(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "old"), 48*time.Hour)
	mkRepo(t, filepath.Join(root, "new"), time.Hour)
	mkRepo(t, filepath.Join(root, "group", "nested"), 24*time.Hour)
	mkRepo(t, filepath.Join(root, "a", "b", "too-deep"), time.Minute)
	mkRepo(t, filepath.Join(root, "node_modules", "dep"), time.Minute)
	mkRepo(t, filepath.Join(root, "new", "submodule"), time.Minute)
	if err := os.MkdirAll(filepath.Join(root, "not-a-repo"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The same root twice must not list anything twice.
	got := Find(context.Background(), []string{root, root, filepath.Join(root, "missing")})
	var names []string
	for _, p := range got {
		names = append(names, p.Name)
	}
	want := []string{"new", "nested", "old"}
	if len(names) != len(want) {
		t.Fatalf("Find = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("Find = %v, want %v", names, want)
		}
	}
}

func TestARootThatIsItselfARepoIsOffered(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, root, time.Hour)
	got := Find(context.Background(), []string{root})
	if len(got) != 1 || got[0].Dir != root {
		t.Fatalf("Find = %+v, want the root itself", got)
	}
}
