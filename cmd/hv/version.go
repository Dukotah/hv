package main

// version.go is `hv version` (also `hv --version`, `hv -v`).
//
// It reports this binary's build identity and, when a daemon is already
// running, the daemon's — because a daemon outlives the binary that started it,
// and "which hv am I running?" usually means "is the daemon older than the hv I
// just installed?". It never starts a daemon to answer.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/Dukotah/hv/internal/buildinfo"
	"github.com/Dukotah/hv/internal/daemon"
)

// versionDaemonTimeout bounds the look at a running daemon. `hv version` must
// answer promptly even when the daemon is wedged.
const versionDaemonTimeout = 2 * time.Second

// daemonVersion is what `hv version` learned about the running daemon.
type daemonVersion struct {
	Running bool   `json:"running"`
	Version string `json:"version,omitempty"`
	PID     int    `json:"pid,omitempty"`
	// SameBuild is true when the daemon reports exactly this binary's
	// identity. A daemon from before builds reported one says nothing, which
	// is reported as a different build: it is older than this one.
	SameBuild bool   `json:"sameBuild"`
	Error     string `json:"error,omitempty"`
}

type versionReport struct {
	buildinfo.Info
	Daemon *daemonVersion `json:"daemon,omitempty"`
}

func runVersion(args []string) int {
	fs := newFlagSet("version")
	asJSON := fs.Bool("json", false, "print the build identity as JSON")
	if code, done := parseNoArgs(fs, args); done {
		return code
	}
	rep := versionReport{Info: buildinfo.Get(), Daemon: probeDaemonVersion()}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(os.Stderr, "hv: %v\n", err)
			return 1
		}
		return 0
	}
	writeVersion(os.Stdout, rep, runtime.GOOS)
	return 0
}

// probeDaemonVersion asks an already-running daemon who it is. It dials
// directly rather than through dialDaemon so that `hv version` stays quiet and
// prints its own, more specific, verdict.
func probeDaemonVersion() *daemonVersion {
	ctx, cancel := context.WithTimeout(context.Background(), versionDaemonTimeout)
	defer cancel()
	c, err := daemon.Dial(ctx, daemon.ClientOptions{Name: clientName(), Version: buildinfo.String()})
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			return &daemonVersion{}
		}
		return &daemonVersion{Error: err.Error()}
	}
	h := c.Hello()
	_ = c.Close()
	return &daemonVersion{
		Running:   true,
		Version:   h.ServerVersion,
		PID:       h.PID,
		SameBuild: h.ServerVersion != "" && h.ServerVersion == buildinfo.String(),
	}
}

// writeVersion renders the human form. goos is a parameter so the advice for
// each platform can be tested from any of them.
func writeVersion(w io.Writer, rep versionReport, goos string) {
	in := rep.Info
	fmt.Fprintf(w, "hv %s\n", in.Version)
	commit := in.Commit
	if commit == "" {
		commit = "unknown"
	} else if in.Dirty {
		commit += " (modified)"
	}
	fmt.Fprintf(w, "  commit  %s\n", commit)
	if in.Date != "" {
		fmt.Fprintf(w, "  date    %s\n", in.Date)
	}
	fmt.Fprintf(w, "  go      %s %s/%s\n", in.GoVersion, in.OS, in.Arch)

	d := rep.Daemon
	switch {
	case d == nil:
	case d.Error != "":
		fmt.Fprintf(w, "  daemon  could not ask it: %s\n", d.Error)
	case !d.Running:
		fmt.Fprintln(w, "  daemon  not running")
	case d.SameBuild:
		fmt.Fprintf(w, "  daemon  pid %d, this build\n", d.PID)
	default:
		fmt.Fprintf(w, "  daemon  pid %d, %s\n", d.PID, versionOrUnknown(d.Version))
		fmt.Fprintf(w, "          the daemon runs a different build from this one; %s picks this one up\n", reloadVerb(goos))
	}
}

// reloadVerb is the command that moves a running daemon onto the installed
// build. On Windows `hv upgrade` hands the agents to a new daemon process, but
// only a daemon that has that code can do it: an older one refuses, and says
// to use `hv restart`.
func reloadVerb(goos string) string {
	if goos == "windows" {
		return "`hv upgrade` (agents keep running; a daemon older than the Windows handoff refuses it) or `hv restart`"
	}
	return "`hv upgrade` (agents keep running) or `hv restart`"
}
