// Package winproc reads the Windows process table.
//
// It exists because hv's two process readers — fleet's discovery scan and the
// hook's "which agent spawned me" walk — were both written against /proc, and
// on Windows both simply answered "unavailable". That left the Console with the
// coarsest possible state on the platform it is most needed on. This is the
// same information from the Win32 side: a Toolhelp snapshot for the tree, and a
// limited-information process handle for start time and image path.
//
// Nothing here needs elevation. PROCESS_QUERY_LIMITED_INFORMATION is granted
// for every process the caller's own account owns, which is every coding agent
// the user started; a process it is refused for costs that one process's detail
// and nothing else.
package winproc

import (
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Entry is one process from the snapshot.
type Entry struct {
	PID  int
	PPID int
	// Name is the image's base name, lower-cased, without ".exe": "claude",
	// "node", "pwsh". That is the shape a Linux comm has, so the callers'
	// name tables work on both platforms unchanged.
	Name string
}

// Snapshot lists every process visible to the caller.
func Snapshot() ([]Entry, error) {
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h) //nolint:errcheck // nothing to do about a failed close

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(h, &pe); err != nil {
		return nil, err
	}
	out := make([]Entry, 0, 256)
	for {
		out = append(out, Entry{
			PID:  int(pe.ProcessID),
			PPID: int(pe.ParentProcessID),
			Name: CleanName(windows.UTF16ToString(pe.ExeFile[:])),
		})
		if err := windows.Process32Next(h, &pe); err != nil {
			break // ERROR_NO_MORE_FILES is the normal end
		}
	}
	return out, nil
}

// CleanName reduces an image name or path to the comm-like form [Entry.Name]
// carries.
func CleanName(image string) string {
	name := strings.ToLower(filepath.Base(strings.ReplaceAll(image, `\`, "/")))
	return strings.TrimSuffix(name, ".exe")
}

// Detail is what a process handle adds to a snapshot entry.
type Detail struct {
	// Started is the process creation time.
	Started time.Time
	// Ticks is the creation time as a raw FILETIME (100ns units since 1601).
	// It identifies one process for the life of the machine: a recycled pid
	// has a different creation time, which is the whole use of it.
	Ticks int64
	// Image is the full path of the executable, "" when unreadable.
	Image string
}

// Query opens pid with limited rights and reads its start time and image path.
// ok is false when the process is gone or belongs to somebody else.
func Query(pid int) (d Detail, ok bool) {
	if pid <= 0 {
		return d, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return d, false
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return d, false
	}
	// A handle can still be opened on a process that has exited but not been
	// released; that is not a live process.
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err == nil && code != stillActive {
		return d, false
	}
	d.Started = time.Unix(0, created.Nanoseconds())
	d.Ticks = int64(created.HighDateTime)<<32 | int64(created.LowDateTime)

	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err == nil {
		d.Image = windows.UTF16ToString(buf[:n])
	}
	return d, true
}

// stillActive is STILL_ACTIVE (STATUS_PENDING), the exit code of a process
// that has not exited.
const stillActive = 259

// Args is a process's command line, split into arguments.
//
// It asks the kernel (NtQueryInformationProcess, ProcessCommandLineInformation)
// with the same limited-query handle Query uses. It does NOT read the target's
// memory: no PROCESS_VM_READ, no ReadProcessMemory — which is the behaviour
// endpoint security flags, and which this package does not do.
func Args(pid int) ([]string, bool) {
	if pid <= 0 {
		return nil, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil, false
	}
	defer windows.CloseHandle(h) //nolint:errcheck

	// The answer is a UNICODE_STRING header followed by the characters it
	// points at, both inside the buffer handed in.
	buf := make([]byte, 2048)
	for try := 0; try < 3; try++ {
		var need uint32
		err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation,
			unsafe.Pointer(&buf[0]), uint32(len(buf)), &need)
		if err == nil {
			line := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String()
			if line == "" {
				return nil, false
			}
			args, err := windows.DecomposeCommandLine(line)
			if err != nil || len(args) == 0 {
				return nil, false
			}
			return args, true
		}
		if int(need) <= len(buf) {
			return nil, false
		}
		buf = make([]byte, need)
	}
	return nil, false
}
