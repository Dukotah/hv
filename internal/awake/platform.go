package awake

import (
	"os"
	"runtime"

	"github.com/Dukotah/hv/internal/platform"
)

// Config describes how to take the hold on this machine.
type Config struct {
	// Reason is the text handed to the OS request list (powercfg /requests,
	// systemd-inhibit --list) so the operator can see who is to blame.
	Reason string

	// HelperPath is the Windows-side keep-awake helper, as a path this process
	// can execute. Under WSL that is the /mnt/c/... path of a `GOOS=windows`
	// build of cmd/hv-awake. It is the ONLY way a WSL-hosted hv can actually
	// stop Windows Modern Standby suspending the machine; without it the WSL
	// inhibitor reports a *DegradedError rather than taking a Linux-side hold
	// that cannot reach Windows power management.
	//
	// Empty means "look at $HV_AWAKE_HELPER", and then "no helper".
	HelperPath string

	// AllowLinuxUnderWSL overrides the degraded verdict and takes the
	// systemd-inhibit hold anyway. Off by default and not recommended: inside
	// WSL it inhibits nothing the user cares about. It exists so a WSL2 setup
	// with a systemd session that genuinely matters can opt in explicitly,
	// rather than this package deciding for them.
	AllowLinuxUnderWSL bool
}

// HelperEnv is the environment variable naming the Windows-side helper.
const HelperEnv = "HV_AWAKE_HELPER"

func (c Config) helperPath() string {
	if c.HelperPath != "" {
		return platform.TranslatePath(c.HelperPath)
	}
	if p := os.Getenv(HelperEnv); p != "" {
		return platform.TranslatePath(p)
	}
	return ""
}

func (c Config) reason() string {
	if c.Reason == "" {
		return "hv: agents are working"
	}
	return c.Reason
}

// New returns the right [Inhibitor] for this platform:
//
//	windows — SetThreadExecutionState, in-process (see inhibit_windows.go)
//	linux   — systemd-inhibit, or, under WSL, the Windows helper bridge
//	darwin  — caffeinate
//	other   — Unsupported, which fails loudly rather than no-opping
//
// It never returns nil, and it never returns an Inhibitor that lies about
// holding.
func New(cfg Config) Inhibitor { return newInhibitor(cfg) }

// Available reports whether a hold can actually be taken on this machine, for
// the current environment (including $HV_AWAKE_HELPER). It asks the real
// constructor rather than switching on runtime.GOOS, because "linux" is not an
// answer: WSL with no Windows helper, and a Linux box with no systemd-inhibit
// on PATH, both have no working mechanism, and a GOOS-only answer would have
// `hv keep-awake` promise a hold it cannot take.
//
// Construction takes no hold and performs no power-state call.
func Available() bool { return AvailableFor(Config{}) }

// AvailableFor is [Available] for an explicit Config, so a caller that passes
// --helper can ask before it switches modes.
func AvailableFor(cfg Config) bool {
	switch newInhibitor(cfg).(type) {
	case unsupportedInhibitor, degradedInhibitor:
		return false
	default:
		return true
	}
}

// Describe returns a one-line description of what this build will try, for
// `hv keep-awake` with no argument. It performs no syscalls and takes no hold.
func Describe(cfg Config) string {
	switch runtime.GOOS {
	case "windows":
		return "SetThreadExecutionState(ES_CONTINUOUS|ES_SYSTEM_REQUIRED|ES_AWAYMODE_REQUIRED)"
	case "darwin":
		return "caffeinate -i -m -s -w <hv pid>"
	case "linux":
		if !platform.IsWSL() {
			return "systemd-inhibit --what=idle:sleep:handle-lid-switch"
		}
		if p := cfg.helperPath(); p != "" {
			return "WSL: Windows helper " + p + " (stdin-bound)"
		}
		return "WSL: DEGRADED — no Windows helper; set " + HelperEnv +
			" to a GOOS=windows build of cmd/hv-awake"
	default:
		return "unsupported on " + runtime.GOOS
	}
}

// wslLimitation and wslFix are the exact words hv says when it is running under
// WSL with no Windows-side helper. They are deliberately specific: "degraded"
// on its own tells an operator nothing, and silently no-opping would have the
// machine suspend mid-run with hv claiming the hold was taken.
const (
	wslLimitation = "a Linux-side inhibitor cannot reach Windows power management, " +
		"so Windows Modern Standby will still suspend this machine while agents work"
	wslFix = "build cmd/hv-awake for GOOS=windows and point " + HelperEnv +
		" (or Config.HelperPath) at its /mnt/c/... path"
)

// WSLDegradedError is the error hv returns when asked to keep the machine awake
// from inside WSL with no Windows-side helper configured.
func WSLDegradedError() *DegradedError {
	return &DegradedError{Mechanism: "wsl-bridge", Limitation: wslLimitation, Fix: wslFix}
}

// degradedInhibitor never takes a hold and always says exactly why, with the
// fix. It is the honest alternative to a silent no-op.
type degradedInhibitor struct{ err *DegradedError }

// Degraded returns an Inhibitor that refuses to hold, reporting err. Exported
// so the WSL path, and tests of it, share one implementation.
func DegradedInhibitor(err *DegradedError) Inhibitor {
	if err == nil {
		err = &DegradedError{Mechanism: "unknown", Limitation: "unspecified", Fix: "unspecified"}
	}
	return degradedInhibitor{err: err}
}

func (d degradedInhibitor) Name() string         { return d.err.Mechanism }
func (d degradedInhibitor) Acquire(string) error { return d.err }
func (d degradedInhibitor) Release() error       { return nil }
func (d degradedInhibitor) Held() bool           { return false }
