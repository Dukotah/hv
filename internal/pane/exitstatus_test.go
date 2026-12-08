package pane

import (
	"errors"
	"os/exec"
	"runtime"
	"testing"
)

func TestNTStatusText(t *testing.T) {
	tests := []struct {
		status int
		want   string
		ok     bool
	}{
		{0, "", false},
		{1, "", false},
		{255, "", false},
		{-1, "", false},
		{0xC000013A, "exit status 0xC000013A (STATUS_CONTROL_C_EXIT: interrupted by ctrl-c or a closed console)", true},
		{0xC0000005, "exit status 0xC0000005 (STATUS_ACCESS_VIOLATION: crashed)", true},
		{0xC0001234, "exit status 0xC0001234", true}, // unnamed, still readable
	}
	for _, tc := range tests {
		got, ok := ntStatusText(tc.status)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ntStatusText(%#x) = %q, %v; want %q, %v", tc.status, got, ok, tc.want, tc.ok)
		}
	}
}

// TestDescribeExitKeepsOrdinaryStatuses: an ordinary exit and a signal read
// exactly as os/exec says them, and the code is still recoverable.
func TestDescribeExitKeepsOrdinaryStatuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	err := exec.Command("sh", "-c", "exit 3").Run()
	got := describeExit(err)
	if got != err {
		t.Fatalf("describeExit rewrote an ordinary status: %v", got)
	}
	var ee *exec.ExitError
	if !errors.As(got, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("code lost: %v", got)
	}

	err = exec.Command("sh", "-c", "kill -9 $$").Run()
	if got := describeExit(err); got == nil || got.Error() != "signal: killed" {
		t.Fatalf("a signal reads %v, want \"signal: killed\"", got)
	}
	if describeExit(nil) != nil {
		t.Fatal("a clean exit must stay nil")
	}
}

// TestExitErrorUnwraps: the decorated error still yields the real status.
func TestExitErrorUnwraps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	var ee *exec.ExitError
	if !errors.As(exec.Command("sh", "-c", "exit 4").Run(), &ee) {
		t.Fatal("no ExitError")
	}
	wrapped := error(&exitError{ExitError: ee, text: "exit status 0xC000013A (x)"})
	var back *exec.ExitError
	if !errors.As(wrapped, &back) || back.ExitCode() != 4 || wrapped.Error() != "exit status 0xC000013A (x)" {
		t.Fatalf("wrapped = %v", wrapped)
	}
}
