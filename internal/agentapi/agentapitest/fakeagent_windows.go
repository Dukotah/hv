package agentapitest

import "golang.org/x/sys/windows"

const exeSuffix = ".exe"

// enableVirtualTerminal turns on VT processing for the fake agent's console
// output. Under a ConPTY the console host parses what a program writes before
// re-rendering it for hv, and without this mode it prints an escape sequence
// as literal text instead of clearing the screen. Real agents (node, Go TUIs)
// set it the same way.
func enableVirtualTerminal() {
	h := windows.Handle(windows.Stdout)
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return
	}
	_ = windows.SetConsoleMode(h, mode|windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
}
