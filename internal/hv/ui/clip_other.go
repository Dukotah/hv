//go:build !windows

package ui

// nativeSetClipboard is a no-op off Windows: OSC 52 through the terminal is the
// clipboard path there, and it is the one that also works over SSH.
func nativeSetClipboard(string) bool { return false }
