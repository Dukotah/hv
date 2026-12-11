package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/config"
)

func TestConfigReportsWhetherTheFileWasRead(t *testing.T) {
	if os.Getenv("HV_TEST_CONFIG_REPORT") == "1" {
		os.Exit(runConfig(nil))
	}
	for _, tt := range []struct {
		name string
		data string
		want string
	}{
		{"missing", "", "not created yet"},
		{"valid", "{}", "(in use)"},
		{"invalid", "{oops", "not in use"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if tt.data != "" {
				if err := os.WriteFile(path, []byte(tt.data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestConfigReportsWhetherTheFileWasRead$")
			cmd.Env = append(os.Environ(), "HV_TEST_CONFIG_REPORT=1", config.PathEnv+"="+path)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("hv config returned %v: %s", err, out)
			}
			if !strings.Contains(string(out), tt.want) {
				t.Fatalf("hv config did not report %q: %s", tt.want, out)
			}
			if tt.name == "invalid" && strings.Contains(string(out), "(in use)") {
				t.Fatalf("rejected config was reported in use: %s", out)
			}
		})
	}
}
