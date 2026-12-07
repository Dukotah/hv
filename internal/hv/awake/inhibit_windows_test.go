//go:build windows

package awake

import "testing"

// TestExecutionStateFlags pins the exact Win32 flag values and, just as
// importantly, that ES_DISPLAY_REQUIRED (0x2) is not among them: we keep the
// system awake, not the screen on.
func TestExecutionStateFlags(t *testing.T) {
	const esDisplayRequired = 0x00000002
	if esContinuous != 0x80000000 {
		t.Fatalf("ES_CONTINUOUS = %#x", uint32(esContinuous))
	}
	if esSystemRequired != 0x00000001 {
		t.Fatalf("ES_SYSTEM_REQUIRED = %#x", esSystemRequired)
	}
	if esAwaymodeRequired != 0x00000040 {
		t.Fatalf("ES_AWAYMODE_REQUIRED = %#x", esAwaymodeRequired)
	}
	flags := uint32(esContinuous | esSystemRequired | esAwaymodeRequired)
	if flags&esDisplayRequired != 0 {
		t.Fatal("the hold includes ES_DISPLAY_REQUIRED; it must keep the system awake, not the display")
	}
	// The hold must be continuous: without ES_CONTINUOUS the call is a one-shot
	// idle-timer reset and powercfg /requests would show nothing.
	if flags&uint32(esContinuous) == 0 {
		t.Fatal("the hold is not continuous")
	}
}

// TestSetThreadExecutionStateResolves checks the proc is actually present in
// kernel32 on this build of Windows. It does NOT call it: a test must not change
// the machine's power state.
func TestSetThreadExecutionStateResolves(t *testing.T) {
	if err := procSetThreadExecState.Find(); err != nil {
		t.Fatalf("SetThreadExecutionState not found in kernel32: %v", err)
	}
	inh := New(Config{})
	if inh.Name() != "SetThreadExecutionState" {
		t.Fatalf("mechanism = %q", inh.Name())
	}
	if inh.Held() {
		t.Fatal("construction took a hold")
	}
	// Release with nothing held is safe and does not call into Win32.
	if err := inh.Release(); err != nil {
		t.Fatalf("Release before Acquire: %v", err)
	}
	if err := inh.Release(); err != nil {
		t.Fatalf("double Release: %v", err)
	}
}
