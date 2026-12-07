package ui

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// nativeSetClipboard puts text on the Windows clipboard directly.
//
// Copy mode also sends OSC 52, which is the right mechanism over SSH and the
// only one on other platforms. But whether a Windows terminal honours an OSC 52
// write depends on the terminal and its settings, and "copied 3 lines" followed
// by a paste of something else is the kind of small lie that makes a tool feel
// broken. When hv is running on the same Windows machine as the clipboard, it
// can simply set it.
func nativeSetClipboard(text string) bool {
	utf16, err := windows.UTF16FromString(text)
	if err != nil {
		return false
	}
	// The clipboard is owned per thread between Open and Close.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if r, _, _ := procOpenClipboard.Call(0); r == 0 {
		return false
	}
	defer procCloseClipboard.Call() //nolint:errcheck

	procEmptyClipboard.Call() //nolint:errcheck

	size := uintptr(len(utf16)) * unsafe.Sizeof(utf16[0])
	h, _, _ := procGlobalAlloc.Call(gmemMoveable, size)
	if h == 0 {
		return false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h) //nolint:errcheck
		return false
	}
	// p is memory the OS just handed us, valid until GlobalUnlock. The copy is
	// done by the OS too, so no Go pointer is ever made from that address.
	procRtlMoveMemory.Call(p, uintptr(unsafe.Pointer(&utf16[0])), size) //nolint:errcheck
	procGlobalUnlock.Call(h)                                            //nolint:errcheck

	if r, _, _ := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		// Ownership only transfers on success.
		procGlobalFree.Call(h) //nolint:errcheck
		return false
	}
	return true
}

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

var (
	user32               = windows.NewLazySystemDLL("user32.dll")
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procOpenClipboard    = user32.NewProc("OpenClipboard")
	procCloseClipboard   = user32.NewProc("CloseClipboard")
	procEmptyClipboard   = user32.NewProc("EmptyClipboard")
	procSetClipboardData = user32.NewProc("SetClipboardData")
	procGlobalAlloc      = kernel32.NewProc("GlobalAlloc")
	procGlobalFree       = kernel32.NewProc("GlobalFree")
	procGlobalLock       = kernel32.NewProc("GlobalLock")
	procGlobalUnlock     = kernel32.NewProc("GlobalUnlock")
	procRtlMoveMemory    = kernel32.NewProc("RtlMoveMemory")
)
