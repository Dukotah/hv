//go:build !windows

package main

// consoleVT is a Windows console question; elsewhere there is no such mode.
func consoleVT() (vt, known bool) { return false, false }
