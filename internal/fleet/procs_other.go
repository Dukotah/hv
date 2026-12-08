//go:build !windows

package fleet

import (
	"context"
	"fmt"
	"runtime"
)

// platformProcs and platformChildMap are the non-/proc process readers. Linux
// never reaches them; Windows has real ones (procs_windows.go); anything else
// says plainly that it has none, and the fleet degrades to the sources that do
// work rather than blanking.
func platformProcs(context.Context) ([]Proc, error) {
	return nil, fmt.Errorf("fleet: process enumeration is not implemented on %s", runtime.GOOS)
}

func platformChildMap(context.Context) (map[int][]int, error) {
	return nil, fmt.Errorf("fleet: the process tree is not implemented on %s", runtime.GOOS)
}
