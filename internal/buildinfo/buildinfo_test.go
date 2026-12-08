package buildinfo

import (
	"runtime"
	"runtime/debug"
	"testing"
)

func vcs(rev, when, modified string) []debug.BuildSetting {
	return []debug.BuildSetting{
		{Key: "vcs", Value: "git"},
		{Key: "vcs.revision", Value: rev},
		{Key: "vcs.time", Value: when},
		{Key: "vcs.modified", Value: modified},
	}
}

func TestResolve(t *testing.T) {
	const rev = "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name            string
		ver, rev, when  string
		bi              *debug.BuildInfo
		wantVer, wantC  string
		wantDate        string
		wantDirty       bool
		wantString      string
		wantGoFromBuild bool
	}{
		{
			name:       "no information at all is dev, not a guess",
			wantVer:    DevVersion,
			wantString: DevVersion,
		},
		{
			name: "release stamp wins and loses its v",
			ver:  "v0.1.0", rev: rev, when: "2026-12-08T10:00:00Z",
			bi:      &debug.BuildInfo{GoVersion: "go1.26.4", Main: debug.Module{Version: "(devel)"}, Settings: vcs("ffff", "2020-01-01T00:00:00Z", "true")},
			wantVer: "0.1.0", wantC: rev, wantDate: "2026-12-08T10:00:00Z",
			wantString: "0.1.0 (0123456789ab)", wantGoFromBuild: true,
		},
		{
			name:       "go install pkg@version reports the module version",
			bi:         &debug.BuildInfo{GoVersion: "go1.26.4", Main: debug.Module{Version: "v0.1.0"}},
			wantVer:    "0.1.0",
			wantString: "0.1.0", wantGoFromBuild: true,
		},
		{
			name:    "checkout build reports dev plus the revision",
			bi:      &debug.BuildInfo{GoVersion: "go1.26.4", Main: debug.Module{Version: "(devel)"}, Settings: vcs(rev, "2026-12-01T00:00:00Z", "false")},
			wantVer: DevVersion, wantC: rev, wantDate: "2026-12-01T00:00:00Z",
			wantString: "dev (0123456789ab)", wantGoFromBuild: true,
		},
		{
			name:    "uncommitted changes are said",
			bi:      &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: vcs(rev, "", "true")},
			wantVer: DevVersion, wantC: rev, wantDirty: true,
			wantString: "dev (0123456789ab, modified)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolve(tc.ver, tc.rev, tc.when, tc.bi)
			if got.Version != tc.wantVer || got.Commit != tc.wantC || got.Date != tc.wantDate || got.Dirty != tc.wantDirty {
				t.Fatalf("resolve = %+v; want version %q commit %q date %q dirty %v",
					got, tc.wantVer, tc.wantC, tc.wantDate, tc.wantDirty)
			}
			if s := got.String(); s != tc.wantString {
				t.Fatalf("String() = %q, want %q", s, tc.wantString)
			}
			if got.OS != runtime.GOOS || got.Arch != runtime.GOARCH {
				t.Fatalf("os/arch = %s/%s, want %s/%s", got.OS, got.Arch, runtime.GOOS, runtime.GOARCH)
			}
			wantGo := runtime.Version()
			if tc.wantGoFromBuild {
				wantGo = tc.bi.GoVersion
			}
			if got.GoVersion != wantGo {
				t.Fatalf("GoVersion = %q, want %q", got.GoVersion, wantGo)
			}
		})
	}
}

// TestGetIsNeverEmpty: whatever built the test binary, the identity is
// printable and names a version.
func TestGetIsNeverEmpty(t *testing.T) {
	in := Get()
	if in.Version == "" || in.GoVersion == "" || in.OS == "" || in.Arch == "" {
		t.Fatalf("Get() has an empty field: %+v", in)
	}
	if String() == "" {
		t.Fatal("String() is empty")
	}
}
