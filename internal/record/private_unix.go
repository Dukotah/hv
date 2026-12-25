//go:build !windows

package record

import "os"

// CreatePrivate creates path for writing, readable and writable by the user
// alone (0600). It fails if path exists: a recording never overwrites a file.
func CreatePrivate(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	// The umask can only remove bits, but say exactly what is meant.
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return f, nil
}

// MkdirPrivate makes dir, and its parents, and leaves dir itself 0700. It is
// for hv's own recordings directory, never for a directory the user named.
func MkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}
