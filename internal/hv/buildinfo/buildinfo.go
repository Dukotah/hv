// Package buildinfo is hv's one build identity: which version, from which
// commit, built when and with what.
//
// It exists so that every place hv names its own build says the same thing:
// `hv version`, the daemon's handshake (HelloResponse.ServerVersion, which
// `hv upgrade` prints), and the client's (HelloRequest.ClientVersion, which the
// daemon logs). A second, independent notion of "which hv is this" would one day
// disagree with the first, and the disagreement would be about exactly the
// question — is the daemon older than this binary? — the user is asking.
//
// Release builds stamp the variables below with -ldflags -X (see
// .goreleaser.yaml). Everything else — `go install ...@v0.1.0`, a plain
// `go build` in a checkout — falls back to what the Go toolchain recorded in
// the binary (runtime/debug.ReadBuildInfo): the module version, and the VCS
// revision and time when the build ran inside a git checkout. Whatever cannot
// be known is reported as unknown rather than guessed.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Stamped at release time with:
//
//	-X github.com/Dukotah/hv/internal/hv/buildinfo.version={{.Version}}
//	-X github.com/Dukotah/hv/internal/hv/buildinfo.commit={{.Commit}}
//	-X github.com/Dukotah/hv/internal/hv/buildinfo.date={{.Date}}
//
// They are unexported vars, not consts, because -X can only set a string var.
var (
	version = ""
	commit  = ""
	date    = ""
)

// DevVersion is what a build with no version information at all reports.
const DevVersion = "dev"

// Info describes one build of hv.
type Info struct {
	// Version is a semver tag ("0.1.0", without the leading v), a Go
	// pseudo-version, or DevVersion.
	Version string `json:"version"`
	// Commit is the full VCS revision, or "" when unknown.
	Commit string `json:"commit,omitempty"`
	// Date is the build or commit time (RFC 3339), or "" when unknown.
	Date string `json:"date,omitempty"`
	// Dirty is true when the build came from a checkout with uncommitted
	// changes, as far as the toolchain could tell.
	Dirty     bool   `json:"dirty,omitempty"`
	GoVersion string `json:"goVersion"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
}

// Get returns this binary's build identity.
func Get() Info {
	bi, _ := debug.ReadBuildInfo()
	return resolve(version, commit, date, bi)
}

// resolve merges the ldflags-stamped values with the toolchain's record. A
// stamped value always wins: it is what the release pipeline deliberately
// wrote. It is separated from Get so the fallback rules can be tested without
// building a binary.
func resolve(ver, rev, when string, bi *debug.BuildInfo) Info {
	in := Info{
		Version:   strings.TrimPrefix(strings.TrimSpace(ver), "v"),
		Commit:    strings.TrimSpace(rev),
		Date:      strings.TrimSpace(when),
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
	}
	if bi != nil {
		if bi.GoVersion != "" {
			in.GoVersion = bi.GoVersion
		}
		// Main.Version is the module version for `go install pkg@vX` and
		// "(devel)" for a build inside the module's own checkout, which says
		// nothing and is not reported.
		if in.Version == "" {
			if mv := bi.Main.Version; mv != "" && mv != "(devel)" {
				in.Version = strings.TrimPrefix(mv, "v")
			}
		}
		var stampedRev bool
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if in.Commit == "" {
					in.Commit = s.Value
				} else {
					stampedRev = true
				}
			case "vcs.time":
				if in.Date == "" {
					in.Date = s.Value
				}
			case "vcs.modified":
				in.Dirty = s.Value == "true"
			}
		}
		// The toolchain's dirty bit describes the toolchain's revision. When a
		// stamped commit overrode it, the bit no longer belongs to the commit
		// being reported. (Release builds run from a clean tag anyway.)
		if stampedRev {
			in.Dirty = false
		}
	}
	if in.Version == "" {
		in.Version = DevVersion
	}
	return in
}

// ShortCommit is the first 12 characters of the commit, or "".
func (in Info) ShortCommit() string {
	if len(in.Commit) > 12 {
		return in.Commit[:12]
	}
	return in.Commit
}

// String is the compact identity used in the daemon handshake and logs, for
// example "0.1.0 (3f2a9c1e4b7d)" or "dev (3f2a9c1e4b7d, modified)". Two builds
// with the same String are, as far as hv can tell, the same build.
func (in Info) String() string {
	var extra []string
	if c := in.ShortCommit(); c != "" {
		extra = append(extra, c)
	}
	if in.Dirty {
		extra = append(extra, "modified")
	}
	if len(extra) == 0 {
		return in.Version
	}
	return fmt.Sprintf("%s (%s)", in.Version, strings.Join(extra, ", "))
}

// String is Get().String(): this binary's identity, as the daemon reports it.
func String() string { return Get().String() }
