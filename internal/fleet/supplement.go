package fleet

import (
	"embed"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"tuios.dev/harness"
)

// hv's supplementary screen rules (manifests/README.md).
//
// The bundled tuios manifests were written mostly from vendor sources, and the
// first screen a freshly installed agent shows — a folder-trust question, a
// login or provider chooser — is often one they have no rule for. Measured
// against the real CLIs, Gemini CLI, Qwen Code and Aider all opened on such a
// screen and hv called them "unknown" when they were waiting on the person.
//
// The rules that close those gaps are kept as harness manifests, in tuios's own
// format so they can go upstream unchanged. harness.Load replaces a bundled
// manifest whole and reads only directories, so they are loaded into a second
// registry of their own and consulted only for a screen the bundled rules have
// no opinion on: they add readings, they never change one tuios made.

//go:embed manifests/*.toml
var supplementFiles embed.FS

// Supplement returns the registry of hv's supplementary rules, loaded once, and
// the harness ids it supplements. nil when it could not be loaded, which costs
// only the extra readings.
func Supplement() (*harness.Registry, map[string]bool) {
	s := supplement()
	return s.reg, s.ids
}

type supplementSet struct {
	reg *harness.Registry
	ids map[string]bool
}

var supplement = sync.OnceValue(func() supplementSet {
	reg, ids, _ := loadSupplement()
	return supplementSet{reg: reg, ids: ids}
})

// loadSupplement writes the embedded manifests to a temporary directory for
// harness.Load, which reads them at once, and removes it again.
func loadSupplement() (*harness.Registry, map[string]bool, []harness.LoadError) {
	entries, err := supplementFiles.ReadDir("manifests")
	if err != nil {
		return nil, nil, nil
	}
	dir, err := os.MkdirTemp("", "hv-manifests-")
	if err != nil {
		return nil, nil, nil
	}
	defer os.RemoveAll(dir)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		data, err := supplementFiles.ReadFile("manifests/" + e.Name())
		if err != nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), data, 0o600); err != nil {
			return nil, nil, nil
		}
	}
	reg, errs := harness.Load(dir)
	if reg == nil {
		return nil, nil, errs
	}
	ids := map[string]bool{}
	for _, id := range reg.IDs() {
		if m := reg.Lookup(id); m != nil {
			if src, _ := m.Source(); src != "bundled" {
				ids[id] = true
			}
		}
	}
	return reg, ids, errs
}
