package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestSaveRoundTripsAndCreatesTheDirectory: what Save writes, LoadFile reads
// back unchanged, and a missing config directory is created.
func TestSaveRoundTripsAndCreatesTheDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "hv", "config.json")
	t.Setenv(PathEnv, path)
	want := Config{
		ProjectRoots:    []string{"/src", `C:\work`},
		Agent:           "opus",
		Agents:          map[string]AgentConfig{"opus": {Command: []string{"claude", "--model", "opus"}}},
		SkipPermissions: true,
		NoBanner:        true,
	}
	if err := Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := LoadFile()
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("Save left its temp file behind: %v", err)
	}
}

// TestSaveRefusesToReplaceABrokenFile is the data-loss guard Save documents:
// a config the user is half-way through editing is not silently replaced by
// whatever the Console wanted to save.
func TestSaveRefusesToReplaceABrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(PathEnv, path)
	broken := []byte(`{"agent": "codex", "project_roots": [`)
	if err := os.WriteFile(path, broken, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(Config{Agent: "claude"}); err == nil {
		t.Fatal("Save replaced a config file it could not parse")
	}
	if got, _ := os.ReadFile(path); string(got) != string(broken) {
		t.Fatalf("the broken file was changed to %q", got)
	}
}

func TestRootsExpandsHomeAndDropsBlanks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	c := Config{ProjectRoots: []string{"~", "~/code", `~\win`, "  ", "/abs", "~user/not-mine"}}
	want := []string{
		home,
		filepath.Join(home, "code"),
		filepath.Join(home, `\win`), // a separator on Windows, a name character elsewhere
		"/abs",
		"~user/not-mine",
	}
	if got := c.Roots(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Roots = %q, want %q", got, want)
	}
}

// TestRootsDefaultsToConventionalDirsThatExist: with nothing configured, the
// home directory and only those of the usual project folders that exist.
func TestRootsDefaultsToConventionalDirsThatExist(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, d := range []string{"projects", "src"} {
		if err := os.Mkdir(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A file named like a project folder is not a root.
	if err := os.WriteFile(filepath.Join(home, "dev"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	want := []string{home, filepath.Join(home, "projects"), filepath.Join(home, "src")}
	if got := (Config{}).Roots(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Roots = %q, want %q", got, want)
	}
}
