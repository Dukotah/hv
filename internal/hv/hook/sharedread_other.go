//go:build !windows

package hook

import "os"

// readSharedDelete is plain os.ReadFile everywhere but Windows.
//
// On Unix a rename over an open file is invisible to the reader — it keeps the
// inode it opened — so nothing special is needed and nothing special is done.
func readSharedDelete(path string) ([]byte, error) { return os.ReadFile(path) }
