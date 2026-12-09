package atomicio

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestWriteFileCreatesAndReplaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "keys.env")

	if err := WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("first write: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "first" {
		t.Fatalf("content = %q, want %q", got, "first")
	}

	// Overwrite must replace cleanly, not append or fail on an existing target (Windows).
	if err := WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatalf("second write: %v", err)
	}
	if got, _ = os.ReadFile(path); string(got) != "second" {
		t.Fatalf("content after replace = %q, want %q", got, "second")
	}

	// The temp file must be renamed away, never left behind.
	assertNoTemp(t, filepath.Dir(path))
}

// TestWriteFileFailureLeavesNoPartialFile: when the final rename cannot
// happen, the target is untouched and no temporary file is left next to it.
// A non-empty directory in the target's place makes the rename fail on every
// OS without needing permissions tricks that root (or Windows) ignores.
func TestWriteFileFailureLeavesNoPartialFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	if err := os.MkdirAll(filepath.Join(target, "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(target, []byte("new contents"), 0o600); err == nil {
		t.Fatal("WriteFile over a non-empty directory succeeded")
	}
	if fi, err := os.Stat(filepath.Join(target, "occupied")); err != nil || !fi.IsDir() {
		t.Fatalf("the existing target was disturbed: %v", err)
	}
	assertNoTemp(t, dir)
}

// TestWriteFileFailureKeepsOldContents: a failed write into a directory that
// cannot be created never truncates anything; the previous file still reads
// back whole.
func TestWriteFileFailureKeepsOldContents(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "roster.json")
	if err := WriteFile(old, []byte("old and whole"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A path whose parent is a regular file cannot be written.
	if err := WriteFile(filepath.Join(old, "child"), []byte("x"), 0o600); err == nil {
		t.Fatal("WriteFile under a regular file succeeded")
	}
	if got, _ := os.ReadFile(old); string(got) != "old and whole" {
		t.Fatalf("old file = %q after an unrelated failed write", got)
	}
	assertNoTemp(t, dir)
}

func TestWriteFileSetsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX permission bits; the DACL is inherited")
	}
	path := filepath.Join(t.TempDir(), "f")
	for _, perm := range []os.FileMode{0o600, 0o644} {
		if err := WriteFile(path, []byte("x"), perm); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != perm {
			t.Errorf("perm = %v, want %v", got, perm)
		}
	}
}

// TestWriteFileConcurrentWritersLeaveAWholeFile: writers racing on one path
// (one process, so a pid-named temp file would be shared) leave exactly one
// writer's whole payload, never a mixture, and no temp files.
func TestWriteFileConcurrentWritersLeaveAWholeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	payloads := []string{strings.Repeat("a", 4096), strings.Repeat("b", 4096), strings.Repeat("c", 4096)}
	if err := WriteFile(path, []byte(payloads[0]), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, p := range payloads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				// Windows may refuse a rename while another writer's rename
				// holds the target; that is a reported error, not a torn file.
				_ = WriteFile(path, []byte(p), 0o600)
			}
		}()
	}
	wg.Wait()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ok := false
	for _, p := range payloads {
		ok = ok || string(got) == p
	}
	if !ok {
		t.Fatalf("file is torn: %d bytes, starts %q", len(got), got[:min(len(got), 8)])
	}
	assertNoTemp(t, dir)
}

func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}
