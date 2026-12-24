//go:build windows

package daemon

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// inspectEndpoint reads the live pipe's security descriptor and holds it to
// what transport_windows.go stamps on it: a protected DACL granting this
// account and SYSTEM, nobody from forbiddenPipeTrustees, and an owner Dial
// would trust. It is the runtime twin of assertEndpointIsPrivate.
//
// Reading a pipe's descriptor by name opens it, as verifyPipeOwner does on
// every dial, so it is retried while the pipe is busy for the same reason.
func inspectEndpoint(ep Endpoint) EndpointReport {
	r := EndpointReport{Addr: ep.Addr}
	if err := validatePipeName(ep.Addr); err != nil {
		r.Problems = append(r.Problems, err.Error())
		return r
	}
	var (
		sd  *windows.SECURITY_DESCRIPTOR
		err error
	)
	for attempt := 0; attempt < ownerQueryAttempts; attempt++ {
		sd, err = windows.GetNamedSecurityInfo(ep.Addr, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION)
		if err == nil || !isPipeBusy(err) {
			break
		}
		time.Sleep(ownerQueryBackoff)
	}
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return r
	}
	if err != nil {
		r.Exists = true
		r.Problems = append(r.Problems, fmt.Sprintf("cannot read the security descriptor of %s: %v", ep.Addr, err))
		return r
	}
	r.Exists = true
	sddl := sd.String()
	if !strings.Contains(sddl, "D:P") {
		r.Problems = append(r.Problems, "the pipe's DACL is not protected: "+sddl)
	}
	dacl, _, derr := sd.DACL()
	switch {
	case derr != nil:
		r.Problems = append(r.Problems, fmt.Sprintf("cannot read the pipe's DACL: %v", derr))
	case dacl == nil:
		r.Problems = append(r.Problems, "the pipe has a NULL DACL, which grants everyone everything")
	}
	for _, bad := range forbiddenPipeTrustees {
		if strings.Contains(sddl, ";"+bad+")") {
			r.Problems = append(r.Problems, fmt.Sprintf("the pipe's DACL grants %s: %s", bad, sddl))
		}
	}
	for _, bad := range []string{"S-1-1-0", "S-1-5-32-545", "S-1-5-11", "S-1-5-7", "S-1-5-4"} {
		if strings.Contains(sddl, bad) {
			r.Problems = append(r.Problems, fmt.Sprintf("the pipe's DACL grants %s: %s", bad, sddl))
		}
	}
	if err := verifyPipeOwner(ep.Addr); err != nil {
		r.Problems = append(r.Problems, err.Error())
	}
	if len(r.Problems) == 0 {
		r.Private = "protected DACL: this account and SYSTEM only"
	}
	return r
}
