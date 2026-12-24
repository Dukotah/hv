//go:build !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// inspectEndpoint checks what transport_unix.go promises: a 0600 socket in a
// 0700 directory, both owned by this user.
func inspectEndpoint(ep Endpoint) EndpointReport {
	r := EndpointReport{Addr: ep.Addr}
	if ep.Addr == "" {
		r.Problems = append(r.Problems, "empty endpoint")
		return r
	}
	dir := filepath.Dir(ep.Addr)
	di, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return r
	case err != nil:
		r.Problems = append(r.Problems, fmt.Sprintf("cannot read the socket directory %s: %v", dir, err))
		return r
	}
	if perm := di.Mode().Perm(); perm&0o077 != 0 {
		r.Problems = append(r.Problems, fmt.Sprintf("the socket directory %s is mode %04o; hv makes it %04o", dir, perm, socketDirMode))
	}
	if !ownedByMe(di) {
		r.Problems = append(r.Problems, fmt.Sprintf("the socket directory %s is owned by another user", dir))
	}

	fi, err := os.Lstat(ep.Addr)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if len(r.Problems) == 0 {
			r.Private = fmt.Sprintf("directory %04o", di.Mode().Perm())
		}
		return r
	case err != nil:
		r.Problems = append(r.Problems, fmt.Sprintf("cannot read %s: %v", ep.Addr, err))
		return r
	}
	r.Exists = true
	if fi.Mode()&os.ModeSocket == 0 {
		r.Problems = append(r.Problems, fmt.Sprintf("%s is not a socket (mode %v); hv will not start a daemon over it", ep.Addr, fi.Mode()))
		return r
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		r.Problems = append(r.Problems, fmt.Sprintf("the socket %s is mode %04o; hv makes it %04o", ep.Addr, perm, socketMode))
	}
	if !ownedByMe(fi) {
		r.Problems = append(r.Problems, fmt.Sprintf("the socket %s is owned by another user", ep.Addr))
	}
	if len(r.Problems) == 0 {
		r.Private = fmt.Sprintf("socket %04o in a %04o directory", fi.Mode().Perm(), di.Mode().Perm())
	}
	return r
}

// ownedByMe reports whether fi belongs to this process's user. A platform
// whose FileInfo carries no uid is given the benefit of the doubt: the mode
// bits are still checked.
func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	return int(st.Uid) == os.Getuid()
}
