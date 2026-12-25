//go:build !windows

package record

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCreatePrivateIsOwnerOnly(t *testing.T) {
	old := syscall.Umask(0) // the widest umask: the mode must not depend on it
	defer syscall.Umask(old)
	dir := filepath.Join(t.TempDir(), "hv", "recordings")
	if err := MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("recordings dir mode = %v, want 0700", fi.Mode().Perm())
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("an existing recordings dir was left %v, want 0700", fi.Mode().Perm())
	}
	path := filepath.Join(dir, "a.cast")
	f, err := CreatePrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("recording mode = %v, want 0600", fi.Mode().Perm())
	}
	if _, err := CreatePrivate(path); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("creating over an existing recording returned %v, want ErrExist", err)
	}
}
