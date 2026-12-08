package winproc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArgsReadsThisProcessesCommandLine(t *testing.T) {
	args, ok := Args(os.Getpid())
	if !ok || len(args) == 0 {
		t.Fatalf("Args(self) = %v, %v", args, ok)
	}
	want := strings.ToLower(filepath.Base(os.Args[0]))
	if got := strings.ToLower(filepath.Base(args[0])); strings.TrimSuffix(got, ".exe") != strings.TrimSuffix(want, ".exe") {
		t.Fatalf("Args(self)[0] = %q, want the test binary %q", args[0], os.Args[0])
	}
	if len(args) != len(os.Args) {
		t.Fatalf("Args(self) has %d arguments, os.Args has %d: %v vs %v", len(args), len(os.Args), args, os.Args)
	}
	if _, ok := Args(0); ok {
		t.Fatal("Args(0) answered")
	}
}
