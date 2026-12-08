// Package atomicio provides crash-safe file writes: write to a sibling temp file, fsync, then
// rename into place. A plain os.WriteFile truncates the target on open and only then refills
// it, so a kill -9 / power loss / OOM in between leaves a truncated or empty file. For any
// state hv must not lose (a user's agent settings file, the roster), that's a data-loss event.
//
// Adapted from the Odysseus project's core/atomic_io.py. os.Rename is atomic on POSIX within a filesystem,
// and on Windows Go's os.Rename replaces an existing target, so the swap is never half-applied.
package atomicio

import (
	"os"
	"path/filepath"
	"strconv"
)

// WriteFile atomically writes data to path with the given permission bits, creating parent
// directories as needed. The temp file carries the live PID so two processes writing the same
// path don't collide on the rename source.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
