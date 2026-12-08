// Package projects finds the places a user might want an agent: their git
// repositories.
//
// It is the half of a session manager that a multiplexer usually leaves to the
// user. Starting an agent should not begin with remembering a path and typing
// `cd`; it should begin with the name of the project. So the Console's project
// picker lists every repository under a few roots, most recently touched
// first, and one keypress puts an agent in it — or takes you to the one that is
// already there.
package projects

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Project is one repository.
type Project struct {
	// Name is the directory's base name, which is also the session name hv
	// gives an agent started there.
	Name string
	// Dir is the absolute path.
	Dir string
	// Touched is when the working tree last saw activity, best effort.
	Touched time.Time
}

// maxDepth is how far below a root a repository may be: root/repo and
// root/group/repo. Deeper than that is somebody's vendored dependency.
const maxDepth = 2

// skip are directory names never worth descending into.
var skip = map[string]bool{
	"node_modules": true, "vendor": true, "target": true, "dist": true, "build": true,
	"AppData": true, "Library": true, "go": true, "venv": true, "__pycache__": true,
	"OneDrive": true, "Downloads": true, "Pictures": true, "Music": true, "Videos": true,
}

// Find lists the repositories under roots, most recently touched first.
//
// It never fails as a whole: a root that does not exist or cannot be read
// contributes nothing, and the rest are still listed. It honours ctx, so a slow
// network home directory costs a short list rather than a hung Console.
func Find(ctx context.Context, roots []string) []Project {
	seen := map[string]bool{}
	var out []Project
	add := func(dir string) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return
		}
		key := strings.ToLower(filepath.Clean(abs))
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, Project{Name: filepath.Base(abs), Dir: abs, Touched: touched(abs)})
	}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if ctx.Err() != nil {
			return
		}
		if isRepo(dir) {
			add(dir)
			return // a repository's subdirectories are its own business
		}
		if depth >= maxDepth {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "$") || skip[name] {
				continue
			}
			walk(filepath.Join(dir, name), depth+1)
		}
	}
	for _, r := range roots {
		if r == "" {
			continue
		}
		walk(r, 0)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Touched.Equal(out[j].Touched) {
			return out[i].Touched.After(out[j].Touched)
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// isRepo reports whether dir is a git working tree. `.git` is a directory in an
// ordinary clone and a file in a worktree or submodule; both count.
func isRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// touched estimates when a repository was last worked in. The index and HEAD
// change on every stage, commit and checkout, which is a far better signal than
// the directory's own mtime (that only moves when a top-level entry is added).
func touched(dir string) time.Time {
	var best time.Time
	for _, p := range []string{
		filepath.Join(dir, ".git", "index"),
		filepath.Join(dir, ".git", "HEAD"),
		filepath.Join(dir, ".git"),
		dir,
	} {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(best) {
			best = st.ModTime()
		}
	}
	return best
}
