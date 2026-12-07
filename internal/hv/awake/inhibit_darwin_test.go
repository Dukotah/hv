//go:build darwin

package awake

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// TestCaffeinateFlags pins the flag set, including the one that is deliberately
// absent: -d would keep the DISPLAY awake, which is not what keep-awake means.
// Build only — nothing is started, so no test changes this machine's power state.
func TestCaffeinateFlags(t *testing.T) {
	inh := New(Config{})
	if inh.Held() {
		t.Fatal("construction took a hold")
	}
	p, ok := inh.(*procInhibitor)
	if !ok {
		t.Skipf("caffeinate unavailable: %s", inh.Name())
	}
	cmd, _, err := p.spec.Build("agents working")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if cmd.Process != nil {
		t.Fatal("Build started the process")
	}
	args := strings.Join(cmd.Args[1:], " ")
	for _, want := range []string{"-i", "-m", "-s", "-w", strconv.Itoa(os.Getpid())} {
		if !strings.Contains(args, want) {
			t.Fatalf("args %q missing %q", args, want)
		}
	}
	if strings.Contains(args, "-d") {
		t.Fatal("caffeinate -d keeps the display awake; keep-awake is about the system")
	}
	if !strings.Contains(p.lifetime(), "SIGKILL") {
		t.Fatalf("lifetime note %q does not state the SIGKILL behaviour", p.lifetime())
	}
}
