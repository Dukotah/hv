//go:build windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// testEndpointSeq keeps generated pipe names unique even when one test body
// runs many times (TestCloseDuringAnEventStormDoesNotPanic loops thirty times
// under one t.Name()), and across a parallel `go test` of the same package.
var testEndpointSeq atomic.Uint64

// testEndpoint returns a private control endpoint for one test.
//
// The Windows flavour cannot use t.TempDir(): the pipe namespace is not the
// filesystem, so there is no per-test directory to hide in and no file to clean
// up. Uniqueness comes from the process id, the test name and a counter
// instead, and the pipe itself disappears when the test's listener closes —
// which also means a crashed test leaves nothing behind for the next run to
// trip over.
func testEndpoint(t *testing.T) Endpoint {
	t.Helper()
	name := strings.NewReplacer("/", "_", `\`, "_", " ", "_").Replace(t.Name())
	if len(name) > 64 {
		name = name[:64]
	}
	return Endpoint{Addr: fmt.Sprintf("%shv-test-%d-%s-%d", PipePrefix,
		windows.GetCurrentProcessId(), name, testEndpointSeq.Add(1))}
}

// assertEndpointIsPrivate fails unless nobody but this user can reach the
// control endpoint. Whoever can write to it can type into the user's coding
// agents, so this is the single most load-bearing assertion in the package.
//
// On Windows the equivalent of the Unix permission bits is the pipe's DACL,
// read back off the live object rather than trusted from the string we passed
// in. "It connected, so it works" is precisely the test that would let a
// world-writable control channel ship.
func assertEndpointIsPrivate(t *testing.T, ep Endpoint) {
	t.Helper()
	// Retried on ERROR_PIPE_BUSY for the reason pipeOwnerInfo documents: this
	// query opens the pipe by name, so it contends with the single instance the
	// accept loop keeps pending. Reading the descriptor is still mandatory —
	// what is tolerated is the race, not an unreadable descriptor.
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
	if err != nil {
		t.Fatalf("read the security descriptor of %s: %v", ep.Addr, err)
	}
	sddl := sd.String()

	// 1. The DACL is PROTECTED, so nothing in the pipe namespace can widen it.
	if !strings.Contains(sddl, "D:P") {
		t.Errorf("DACL is not protected (want D:P): %s", sddl)
	}
	// 2. There is a DACL at all. A NULL DACL grants everyone everything, and
	//    it is the failure mode a hand-rolled SECURITY_ATTRIBUTES falls into.
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("read DACL: %v", err)
	}
	if dacl == nil {
		t.Fatal("the pipe has a NULL DACL, which grants everyone everything")
	}
	// 3. Exactly two ACEs: this account and SYSTEM. A third is a regression
	//    even if it looks harmless.
	if dacl.AceCount != 2 {
		t.Errorf("DACL has %d ACEs, want 2 (this account + SYSTEM): %s", dacl.AceCount, sddl)
	}
	// 4. This account is granted.
	sid, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	// The built-in Administrator account (RID 500) is printed as the alias LA
	// rather than as its SID, and that is the account a CI runner uses.
	granted := strings.Contains(sddl, sid) || (strings.HasSuffix(sid, "-500") && strings.Contains(sddl, ";LA)"))
	if !granted {
		t.Errorf("DACL does not grant this account (%s): %s", sid, sddl)
	}
	// 5. SYSTEM is granted, in either alias or SID form.
	if !strings.Contains(sddl, ";SY)") && !strings.Contains(sddl, "S-1-5-18") {
		t.Errorf("DACL does not grant SYSTEM: %s", sddl)
	}
	// 6. Nobody else is. This is the whole point.
	for _, bad := range forbiddenPipeTrustees {
		if strings.Contains(sddl, ";"+bad+")") {
			t.Errorf("DACL grants %s, which must never reach the control pipe: %s", bad, sddl)
		}
	}
	for _, bad := range []string{
		"S-1-1-0",      // Everyone
		"S-1-5-32-545", // BUILTIN\Users
		"S-1-5-11",     // Authenticated Users
		"S-1-5-7",      // Anonymous Logon
		"S-1-5-4",      // Interactive
	} {
		if strings.Contains(sddl, bad) {
			t.Errorf("DACL grants well-known SID %s: %s", bad, sddl)
		}
	}
	// 7. We own it, which is what every Dial re-checks before trusting a pipe
	//    somebody else may have created first.
	if err := verifyPipeOwner(ep.Addr); err != nil {
		t.Errorf("verifyPipeOwner rejected our own pipe: %v", err)
	}
}

// assertEndpointIsGone checks that a shut-down daemon left nothing behind.
// There is no file to look for: the pipe object is destroyed when its last
// server handle closes, so the observable fact is that nothing answers.
func assertEndpointIsGone(t *testing.T, ep Endpoint) {
	t.Helper()
	if _, err := DefaultTransport().Dial(context.Background(), ep); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("the pipe survived shutdown: dial err = %v, want ErrNotRunning", err)
	}
}

// assertEndpointStillExists is a no-op on Windows, deliberately.
//
// On Unix this guards a daemon that lost the single-instance race unlinking the
// winner's socket. A named pipe has no filesystem entry to unlink — removeEndpoint
// is a no-op for exactly that reason — so the bug it pins cannot exist here, and
// the caller's follow-up "the winner is still dialable" assertion is the real
// test on both platforms.
func assertEndpointStillExists(*testing.T, Endpoint) {}
