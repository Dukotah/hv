// Package atomicio writes files so that a reader, or the next start after a
// crash, sees either the old contents or the new ones, never a mixture.
//
// os.WriteFile truncates the target first and refills it second. A kill, an
// OOM or a power cut between the two leaves the file empty or cut short, and
// for the files hv keeps (the user's agent settings with hv's hooks in them,
// the roster that `hv restore` reads) an empty file is lost data, not a
// glitch. So the new contents go to a temporary file in the same directory,
// are flushed to disk, and only then take the target's name in one rename.
// The temporary file has to be a sibling: a rename is only atomic within one
// filesystem.
package atomicio

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// WriteFile replaces path with data, atomically, creating missing parent
// directories (0755). The file ends up with permission bits perm.
//
// On failure path is untouched and no temporary file is left behind.
//
// The rename replaces an existing target on every platform: POSIX rename(2)
// does by definition, and on Windows os.Rename uses MoveFileEx with
// MOVEFILE_REPLACE_EXISTING. Windows can still refuse the rename while another
// process holds the target open without FILE_SHARE_DELETE; that is reported as
// an error rather than retried, because the caller knows whether a retry is
// safe and this package does not.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("atomicio: create %s: %w", dir, err)
	}
	// A random name, not one derived from the pid: two goroutines of the same
	// process writing the same path would otherwise share a temporary file.
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("atomicio: create temporary file for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("atomicio: write %s: %w", tmpName, err)
	}
	// CreateTemp makes the file 0600; set the caller's bits before the file
	// becomes visible under its real name. (Windows maps this to the
	// read-only attribute only, which is all it has.)
	if err := tmp.Chmod(perm); err != nil {
		return fmt.Errorf("atomicio: chmod %s: %w", tmpName, err)
	}
	// Without the sync, a crash after the rename can leave the new name
	// pointing at blocks that were never written: the very empty file this
	// package exists to prevent.
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("atomicio: sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("atomicio: close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("atomicio: replace %s: %w", path, err)
	}
	committed = true
	syncDir(dir)
	return nil
}

// syncDir makes the rename itself durable on POSIX, where a directory entry
// is data of its own. Best effort: the new contents are already safe, and a
// filesystem that cannot sync a directory has nothing better to offer.
// Windows cannot open a directory this way and needs no such step.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
