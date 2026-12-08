//go:build !windows

package agentapitest

const exeSuffix = ""

// enableVirtualTerminal is a no-op: a Unix PTY passes escape sequences through.
func enableVirtualTerminal() {}
