//go:build linux

package awake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/platform"
)

// TestNewUnderWSLIsDegradedWithoutAHelper is the lane's whole thesis in one
// test: on this machine (WSL) a systemd-inhibit hold would reach nothing, so hv
// must report a named degradation instead of taking it and claiming success.
//
// None of these tests acquire a real systemd-inhibit lock; construction only.
func TestNewUnderWSLIsDegradedWithoutAHelper(t *testing.T) {
	t.Setenv(HelperEnv, "")
	inh := New(Config{})
	if platform.IsWSL() {
		if inh.Name() != "wsl-bridge" {
			t.Fatalf("under WSL, mechanism = %q, want wsl-bridge", inh.Name())
		}
		err := inh.Acquire("agents working")
		d, ok := Degraded(err)
		if !ok {
			t.Fatalf("under WSL with no helper, Acquire returned %v; want a *DegradedError", err)
		}
		if !strings.Contains(d.Limitation, "Windows power management") {
			t.Fatalf("limitation %q does not name the limitation", d.Limitation)
		}
		if !strings.Contains(d.Fix, HelperEnv) || !strings.Contains(d.Fix, "hv-awake") {
			t.Fatalf("fix %q does not say what would fix it", d.Fix)
		}
		if inh.Held() {
			t.Fatal("degraded WSL inhibitor reports a hold")
		}
		if !strings.Contains(Describe(Config{}), "DEGRADED") {
			t.Fatalf("Describe = %q, want it to warn", Describe(Config{}))
		}
		return
	}
	// Native Linux: either systemd-inhibit or an honest unsupported shim, and in
	// neither case does construction take a hold.
	if inh.Held() {
		t.Fatal("construction took a hold")
	}
	if name := inh.Name(); !strings.HasPrefix(name, "systemd-inhibit") {
		t.Fatalf("native Linux mechanism = %q", name)
	}
}

func TestWSLBridgeHoldsAndReleasesAStubHelper(t *testing.T) {
	// A stub standing in for a GOOS=windows cmd/hv-awake reached over /mnt/c:
	// it holds its stdin open and exits on EOF, which is the contract the real
	// helper implements via awake.RunHelper. Nothing here touches power state.
	dir := t.TempDir()
	helper := filepath.Join(dir, "hv-awake-stub")
	script := "#!/bin/sh\nexec cat >/dev/null\n"
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	inh := newWSLBridge(helper)
	t.Cleanup(func() { _ = inh.Release() })
	if err := inh.Acquire("agents working"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !inh.Held() {
		t.Fatal("bridge did not hold")
	}
	if err := inh.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if inh.Held() {
		t.Fatal("bridge still held after Release")
	}
	if err := inh.Release(); err != nil {
		t.Fatalf("double Release: %v", err)
	}
}

func TestWSLBridgeMissingHelperIsDegraded(t *testing.T) {
	inh := newWSLBridge(filepath.Join(t.TempDir(), "absent.exe"))
	err := inh.Acquire("agents working")
	d, ok := Degraded(err)
	if !ok {
		t.Fatalf("Acquire returned %v, want a *DegradedError", err)
	}
	if !strings.Contains(d.Fix, HelperEnv) {
		t.Fatalf("fix %q does not name %s", d.Fix, HelperEnv)
	}
	if inh.Held() {
		t.Fatal("held with no helper on disk")
	}
}

// TestAllowLinuxUnderWSLIsOptIn proves the override exists and is explicit: the
// default must never silently take a hold that cannot reach Windows.
func TestAllowLinuxUnderWSLIsOptIn(t *testing.T) {
	if !platform.IsWSL() {
		t.Skip("not running under WSL")
	}
	inh := New(Config{AllowLinuxUnderWSL: true})
	if inh.Name() == "wsl-bridge" {
		t.Fatal("AllowLinuxUnderWSL still produced the degraded bridge")
	}
	if inh.Held() {
		t.Fatal("construction took a hold")
	}
}

func TestSystemdInhibitSpecFlags(t *testing.T) {
	// Construction and command shape only: Build must not start anything, and
	// the test must not acquire a real inhibitor lock.
	p, ok := newSystemdInhibit("/usr/bin/systemd-inhibit").(*procInhibitor)
	if !ok {
		t.Fatal("newSystemdInhibit did not return a procInhibitor")
	}
	cmd, keep, err := p.spec.Build("agents working")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer keep.Close()
	if cmd.Process != nil {
		t.Fatal("Build started the process")
	}
	args := strings.Join(cmd.Args, " ")
	for _, want := range []string{"--what=idle:sleep:handle-lid-switch", "--mode=block", "--why=agents working", "cat"} {
		if !strings.Contains(args, want) {
			t.Fatalf("args %q missing %q", args, want)
		}
	}
	if cmd.Stdin == nil {
		t.Fatal("no lifetime pipe on stdin; a SIGKILLed hv would orphan the inhibitor")
	}
	if keep == nil {
		t.Fatal("no lifetime closer returned")
	}
}
