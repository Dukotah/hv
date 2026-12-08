//go:build windows

package daemon

// The Windows half of the degradation, tested as far as it can be: the platform
// cannot do an in-place upgrade, so what is testable is exactly that it says so
// and names the real obstacle rather than hiding behind "unsupported".
//
// This file cannot be run from a Linux checkout. `GOOS=windows go build` and
// `go vet` keep it compiling; it is the Windows CI run that executes it.

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestWindowsRefusesTheUpgradeAndSaysWhy.
//
// A user whose agents are at stake needs the reason, not a code: "it cannot be
// done here, and here is what to do instead" is actionable, "unimplemented" is
// not. The specific words matter because they are the only place the ConPTY
// constraint is explained to someone holding a half-finished task.
func TestWindowsRefusesTheUpgradeAndSaysWhy(t *testing.T) {
	t.Parallel()
	up := NewUpgrader(UpgradeConfig{Source: nil})
	ok, why := up.Supported()
	if ok {
		t.Fatal("Windows reported an in-place upgrade as supported; there is no execve to do it with")
	}
	for _, want := range []string{"ConPTY", "execve", "WSL"} {
		if !strings.Contains(why, want) {
			t.Errorf("the refusal does not mention %q: %s", want, why)
		}
	}
	err := up.Upgrade(context.Background())
	if err == nil {
		t.Fatal("Upgrade succeeded on Windows")
	}
	if !strings.Contains(err.Error(), "ConPTY") {
		t.Errorf("the error does not carry the reason: %v", err)
	}
	// It must not be a nil-error no-op dressed as success, and it must not
	// panic on a nil Source either: the verb is reachable from any client.
	if errors.Is(err, context.Canceled) {
		t.Error("the refusal was reported as a cancellation")
	}
}
