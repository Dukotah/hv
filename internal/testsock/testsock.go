// Package testsock gives tests a directory short enough to hold a unix socket.
//
// A unix socket's path must fit in sockaddr_un.sun_path: 104 bytes on macOS
// and the BSDs, 108 on Linux, terminator included. t.TempDir() embeds the
// test's name, and on macOS it sits under $TMPDIR, which is already
// /var/folders/xx/<28 chars>/T/ — so a socket in t.TempDir() of a test with a
// descriptive name fails to bind with a bare "invalid argument". Linux CI never
// noticed because /tmp is four bytes. Every test that binds or dials a socket
// takes its directory from here instead.
package testsock

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// maxBase is the longest temp-dir prefix used as is. Past it the directory
// goes under /tmp instead, which exists on every unix and keeps the whole
// socket path (base + "/hv" + 10 random digits + "/" + a short file name) far
// inside the smallest limit.
const maxBase = 40

// Dir returns a fresh, private (0700) directory for a test's sockets, removed
// when the test ends. On Windows, where hv uses named pipes and paths have no
// such limit, it is just t.TempDir().
func Dir(t testing.TB) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	base := os.TempDir()
	if len(base) > maxBase {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "hv")
	if err != nil {
		t.Fatalf("testsock: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// Path is a socket path named name inside a fresh Dir.
func Path(t testing.TB, name string) string {
	t.Helper()
	return filepath.Join(Dir(t), name)
}
