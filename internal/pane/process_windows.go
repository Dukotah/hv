package pane

import (
	"syscall"

	"github.com/Dukotah/hv/internal/platform"
)

// paneSysProcAttr returns nil on Windows.
//
// There is no session or controlling terminal to join: a ConPTY *is* the
// pseudoconsole, and x/conpty attaches the child to it through
// PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE in the startup info, where os/exec's
// SysProcAttr cannot reach. Resize works through the ConPTY handle rather than
// through a signal, which is why [Pane.Resize] goes via xpty.Pty.Resize and not
// via TIOCSWINSZ.
//
// Setting CREATE_NEW_PROCESS_GROUP here would be actively wrong: it would
// detach the child from the pseudoconsole's console group, and on Windows
// [killTree] walks the tree with taskkill /T anyway, so nothing needs it.
func paneSysProcAttr() *syscall.SysProcAttr { return nil }

// killPaneTree walks the child's tree with taskkill /T. There is no process
// group to get wrong here: paneSysProcAttr deliberately does not create one,
// and taskkill is given a pid, not a group.
func killPaneTree(pid int) error { return platform.KillProcessTree(pid) }
