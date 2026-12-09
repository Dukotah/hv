//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSaveLeavesTheOldFileIntactWhenTheWriteFails: the atomic rename is the
// whole point of using atomicio, so a failed write must leave the previous
// config untouched and no temp file behind.
func TestSaveLeavesTheOldFileIntactWhenTheWriteFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	old := []byte("{\"agent\": \"codex\"}\n")
	if err := os.WriteFile(path, old, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	t.Setenv(PathEnv, path)

	if err := Save(Config{Agent: "claude"}); err == nil {
		t.Fatal("Save succeeded with a read-only directory")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the old config: %v", err)
	}
	if string(got) != string(old) {
		t.Fatalf("the old config changed to %q", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".config.json.tmp.") {
			t.Errorf("left temp file %q behind", e.Name())
		}
	}
}
