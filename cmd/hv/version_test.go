package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/buildinfo"
)

func testInfo() buildinfo.Info {
	return buildinfo.Info{
		Version: "0.1.0", Commit: "0123456789abcdef", Date: "2026-12-08T10:00:00Z",
		GoVersion: "go1.26.4", OS: "linux", Arch: "amd64",
	}
}

func TestWriteVersion(t *testing.T) {
	cases := []struct {
		name   string
		d      *daemonVersion
		goos   string
		want   []string
		absent []string
	}{
		{
			name: "no daemon",
			d:    &daemonVersion{},
			want: []string{"hv 0.1.0\n", "commit  0123456789abcdef", "date    2026-12-08", "go      go1.26.4 linux/amd64", "daemon  not running"},
		},
		{
			name:   "same build",
			d:      &daemonVersion{Running: true, PID: 42, Version: "0.1.0 (0123456789ab)", SameBuild: true},
			want:   []string{"daemon  pid 42, this build"},
			absent: []string{"different build"},
		},
		{
			name: "older daemon on linux points at upgrade",
			d:    &daemonVersion{Running: true, PID: 42, Version: "dev (ffff)"},
			goos: "linux",
			want: []string{"pid 42, dev (ffff)", "different build", "`hv upgrade`"},
		},
		{
			name: "older daemon on windows points at upgrade, and at restart for a daemon too old to hand over",
			d:    &daemonVersion{Running: true, PID: 42},
			goos: "windows",
			want: []string{"an unversioned build", "`hv upgrade`", "refuses it", "`hv restart` picks"},
		},
		{
			name: "unreachable daemon is said, not hidden",
			d:    &daemonVersion{Error: "access denied"},
			want: []string{"could not ask it: access denied"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			writeVersion(&b, versionReport{Info: testInfo(), Daemon: tc.d}, tc.goos)
			out := b.String()
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("output missing %q:\n%s", w, out)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(out, a) {
					t.Errorf("output should not contain %q:\n%s", a, out)
				}
			}
		})
	}
}

func TestWriteVersionUnknownCommit(t *testing.T) {
	in := testInfo()
	in.Commit, in.Date = "", ""
	var b bytes.Buffer
	writeVersion(&b, versionReport{Info: in}, "linux")
	if !strings.Contains(b.String(), "commit  unknown") || strings.Contains(b.String(), "date") {
		t.Fatalf("unexpected output:\n%s", b.String())
	}
}

// TestVersionJSONShape pins the field names scripts will read.
func TestVersionJSONShape(t *testing.T) {
	raw, err := json.Marshal(versionReport{Info: testInfo(), Daemon: &daemonVersion{Running: true, PID: 7, Version: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"version", "commit", "date", "goVersion", "os", "arch", "daemon"} {
		if _, ok := got[k]; !ok {
			t.Errorf("JSON missing %q: %s", k, raw)
		}
	}
	d, _ := got["daemon"].(map[string]any)
	for _, k := range []string{"running", "version", "pid", "sameBuild"} {
		if _, ok := d[k]; !ok {
			t.Errorf("daemon JSON missing %q: %s", k, raw)
		}
	}
}
