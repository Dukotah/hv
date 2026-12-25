//go:build windows

// Package winconpty is what a process needs in order to keep a ConPTY alive
// after the process that created it has exited. It is the measured half of
// issue #55 (an `hv upgrade` that keeps agents running on Windows); the design
// and the evidence are in docs/ADR-002-windows-upgrade.md.
//
// # The finding
//
// A pseudoconsole is not bound to the process that called CreatePseudoConsole.
// It is a conhost.exe running in headless mode, and that conhost stays up, with
// the agent attached to it, for as long as ANY process holds the write end of
// its signal pipe. When the last holder goes, conhost shuts down and takes the
// agent with it. So the creator can hand the pseudoconsole to a successor by
// giving it the signal pipe and the two data pipes before it exits, and the
// agent never notices: same process, same console, same input and output.
// Handing over the data pipes alone is not enough — measured, the agent dies
// with the creator — which is what makes the signal pipe the lifeline.
//
// The same fact is the "no orphaned agent" guarantee: a successor that is
// killed closes the last signal handle, and conhost ends the agent. Nothing
// hv-specific has to be right for that to happen.
//
// # What it costs, and why it is checked
//
// Windows does not document either piece this package relies on:
//
//   - the HPCON that CreatePseudoConsole returns points at a struct of three
//     handles (signal pipe, console reference, conhost process), and
//   - a resize is a 6-byte packet on the signal pipe (PTY_SIGNAL_RESIZE_WINDOW,
//     width, height), which is all ResizePseudoConsole itself writes.
//
// Both come from the open-source ConPTY in microsoft/terminal
// (src/winconpty/winconpty.cpp), which is the code the in-box kernelbase is
// built from, and both have been unchanged since ConPTY shipped in 1809. They
// are still undocumented, so [Inspect] does not trust the layout: it reads the
// struct with ReadProcessMemory rather than dereferencing it, and refuses
// unless the first handle really is a pipe and the third really is a
// conhost.exe or OpenConsole.exe process. A Windows build that changed the
// layout makes the handoff refuse with [ErrLayout]; it cannot make it
// half-work.
package winconpty

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrLayout means the pseudoconsole handle did not look like the struct this
// package knows. The caller must treat the pseudoconsole as one it cannot hand
// over, and say so, rather than guess.
var ErrLayout = errors.New("winconpty: the pseudoconsole does not have the layout this build expects")

// Handles are the kernel objects behind one pseudoconsole. They are this
// process's handle values; to give them to another process, duplicate them
// (DuplicateHandle, or inheritance through PROC_THREAD_ATTRIBUTE_HANDLE_LIST).
type Handles struct {
	// Signal is the write end of conhost's signal pipe. Holding it is what
	// keeps conhost, and so the agent, alive. Resizes are written to it.
	Signal windows.Handle
	// Reference is the console reference conhost hands to a client being
	// attached. A successor only needs it to start NEW processes in this
	// pseudoconsole; an attached agent survives without it (measured).
	Reference windows.Handle
	// Conhost is the headless conhost.exe (or OpenConsole.exe) process.
	Conhost windows.Handle
}

// pseudoConsole is microsoft/terminal's struct _PseudoConsole.
type pseudoConsole struct {
	signal, reference, conhost windows.Handle
}

// Inspect returns the handles behind hpc, a value CreatePseudoConsole returned
// in THIS process, after checking that they are what they claim to be.
func Inspect(hpc windows.Handle) (Handles, error) {
	if hpc == 0 || hpc == windows.InvalidHandle {
		return Handles{}, fmt.Errorf("%w: null pseudoconsole handle", ErrLayout)
	}
	var pc pseudoConsole
	var n uintptr
	// ReadProcessMemory on ourselves, rather than a pointer conversion: an
	// HPCON from a Windows build with a different design need not point at
	// readable memory at all, and this turns that case into an error instead
	// of a crash.
	if err := windows.ReadProcessMemory(windows.CurrentProcess(), uintptr(hpc),
		(*byte)(unsafe.Pointer(&pc)), unsafe.Sizeof(pc), &n); err != nil || n != unsafe.Sizeof(pc) {
		return Handles{}, fmt.Errorf("%w: cannot read it (%v)", ErrLayout, err)
	}
	h := Handles{Signal: pc.signal, Reference: pc.reference, Conhost: pc.conhost}
	if err := check(h); err != nil {
		return Handles{}, err
	}
	return h, nil
}

func check(h Handles) error {
	if h.Signal == 0 || h.Reference == 0 || h.Conhost == 0 ||
		h.Signal == h.Reference || h.Signal == h.Conhost || h.Reference == h.Conhost {
		return fmt.Errorf("%w: three distinct handles expected", ErrLayout)
	}
	if ft, err := windows.GetFileType(h.Signal); err != nil || ft != windows.FILE_TYPE_PIPE {
		return fmt.Errorf("%w: the signal handle is not a pipe", ErrLayout)
	}
	img, err := imageName(h.Conhost)
	if err != nil {
		return fmt.Errorf("%w: the conhost handle is not a process: %v", ErrLayout, err)
	}
	switch strings.ToLower(filepath.Base(img)) {
	case "conhost.exe", "openconsole.exe":
		return nil
	default:
		return fmt.Errorf("%w: the conhost handle is %s", ErrLayout, img)
	}
}

func imageName(proc windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(proc, 0, &buf[0], &n); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// ptySignalResizeWindow is PTY_SIGNAL_RESIZE_WINDOW in microsoft/terminal.
const ptySignalResizeWindow = 8

// Resize asks the conhost behind signal to resize its console to cols x rows.
// It is what ResizePseudoConsole does, for a process that holds the signal
// pipe but not the HPCON (which is a pointer into its creator's memory).
func Resize(signal windows.Handle, cols, rows int) error {
	if cols < 1 || rows < 1 || cols > 0x7fff || rows > 0x7fff {
		return fmt.Errorf("winconpty: resize to %dx%d: out of range", cols, rows)
	}
	pkt := [3]uint16{ptySignalResizeWindow, uint16(cols), uint16(rows)}
	b := unsafe.Slice((*byte)(unsafe.Pointer(&pkt[0])), unsafe.Sizeof(pkt))
	var w uint32
	if err := windows.WriteFile(signal, b, &w, nil); err != nil {
		return fmt.Errorf("winconpty: resize: %w", err)
	}
	if int(w) != len(b) {
		return fmt.Errorf("winconpty: resize: short write (%d of %d bytes)", w, len(b))
	}
	return nil
}
