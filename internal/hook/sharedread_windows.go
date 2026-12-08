package hook

import (
	"io"
	"os"
	"syscall"
)

// readSharedDelete reads a file while explicitly permitting a concurrent
// rename or delete of it.
//
// THIS IS WHY THE WHOLE ATOMIC-WRITE DESIGN WORKS ON WINDOWS AT ALL. Writers
// here publish state by renaming a temp file over the target, which on Unix is
// atomic and invisible to readers. On Windows a rename onto a path fails with
// "Access is denied" while ANY handle to it is open without FILE_SHARE_DELETE
// — and os.Open does not ask for FILE_SHARE_DELETE. So hv reading its own
// state files was enough to make the agent's hook writes fail, which is not a
// race that retrying can win: as long as a reader is reading, the writer cannot
// publish.
//
// The symptom was state that silently stopped updating — an agent shown as
// working while it sat waiting for input — on the one platform the owner
// actually uses. It was found by compiling this package's test suite for
// Windows and running it there; on Linux the design is simply correct.
//
// Opening with all three share modes is the fix, and it costs the reader
// nothing: it may still read every byte, and a rename that lands mid-read
// leaves it reading the bytes it already had rather than failing.
func readSharedDelete(path string) ([]byte, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(
		p,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	return io.ReadAll(f)
}
