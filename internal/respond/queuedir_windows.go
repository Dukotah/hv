package respond

import (
	"fmt"
	"sync"

	"golang.org/x/sys/windows"
)

// securedQueueDirs remembers directories already stamped by this process, so
// the DACL is set once per directory rather than on every queue operation.
var securedQueueDirs sync.Map

// secureQueueDir gives the queue directory a PROTECTED DACL that grants only
// the current account and SYSTEM, inherited by every file created in it.
//
// Queued messages are prompts on their way into the user's agents, so they
// get the same parity decision as the daemon's control pipe (see
// daemon.controlPipeSDDL): the Unix side is a 0700 directory of 0600 files,
// and the Windows equivalent of a mode is a DACL. os.MkdirAll's 0700 is
// ignored on Windows, so without this the directory simply inherits its
// parent's ACL — which under %LOCALAPPDATA% also grants Administrators, and
// under $HV_QUEUE_DIR or the temp-dir fallback can grant anyone.
//
// It is applied to an existing directory too, not only a new one: a queue
// directory created by an older hv has the inherited ACL, and setting a
// directory's DACL also re-applies inheritance to the files already in it.
//
// It fails closed. A queue that cannot be made private is not used, the same
// way the daemon refuses to listen on a pipe it cannot protect.
func secureQueueDir(dir string) error {
	if _, done := securedQueueDirs.Load(dir); done {
		return nil
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("respond: queue dir: resolve the current account: %w", err)
	}
	// OICI: files and subdirectories inherit both ACEs. FA: full access.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + u.User.Sid.String() + ")(A;OICI;FA;;;SY)")
	if err != nil {
		return fmt.Errorf("respond: queue dir: build DACL: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("respond: queue dir: build DACL: %w", err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("respond: queue dir %s: set a private DACL: %w", dir, err)
	}
	securedQueueDirs.Store(dir, struct{}{})
	return nil
}
