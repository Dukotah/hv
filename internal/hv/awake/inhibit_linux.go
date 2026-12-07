//go:build linux

package awake

import (
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/Dukotah/hv/internal/platform"
)

// newInhibitor picks the Linux mechanism. The WSL branch is the whole reason
// this package exists: TUIOS's keep-awake uses systemd-inhibit here, and from
// inside WSL that reaches nothing, so a fleet of agents gets suspended mid-run.
func newInhibitor(cfg Config) Inhibitor {
	if platform.IsWSL() && !cfg.AllowLinuxUnderWSL {
		if helper := cfg.helperPath(); helper != "" {
			return newWSLBridge(helper)
		}
		// Do NOT fall back to systemd-inhibit and do NOT no-op: say what is wrong
		// and what would fix it, and let hv surface it.
		return DegradedInhibitor(WSLDegradedError())
	}
	path, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		return Unsupported("systemd-inhibit (not found)")
	}
	return newSystemdInhibit(path)
}

// newSystemdInhibit holds via `systemd-inhibit ... cat`, with cat's stdin a
// pipe we own. Why cat: systemd-inhibit holds the lock for the lifetime of the
// command it runs, and the command we want is "stay alive exactly as long as hv
// does". A pipe gives that for free — when hv dies, even on SIGKILL, the kernel
// closes the write end, cat sees EOF, exits, and systemd drops the inhibitor.
// A PID file or a sleep would leave the lock held by an orphan.
func newSystemdInhibit(path string) Inhibitor {
	return newProcInhibitor(spec{
		Name:       "systemd-inhibit",
		Lifetime:   "inherited pipe: hv's death closes the write end, cat sees EOF, systemd-inhibit exits",
		StartGrace: defaultStartGrace,
		Build: func(reason string) (*exec.Cmd, io.Closer, error) {
			r, w, err := os.Pipe()
			if err != nil {
				return nil, nil, fmt.Errorf("awake: systemd-inhibit: pipe: %w", err)
			}
			cmd := exec.Command(path,
				// idle: stop idle-based suspend. sleep: stop explicit suspend
				// requests. handle-lid-switch: stop a lid close suspending us,
				// which is the case the operator actually hits.
				"--what=idle:sleep:handle-lid-switch",
				"--who=hv",
				"--why="+reason,
				"--mode=block",
				"cat",
			)
			cmd.Stdin = r
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
			// The child keeps r; we keep w as the lifetime binding.
			cmd.ExtraFiles = nil
			return cmd, pipeCloser{r: r, w: w}, nil
		},
	})
}

// newWSLBridge runs a GOOS=windows build of cmd/hv-awake, reached through its
// /mnt/c/... path, and binds its lifetime to ours through its stdin. The helper
// takes the real SetThreadExecutionState hold on the Windows side — the only
// place a hold means anything for this machine — and exits on EOF, so a killed
// hv cannot leave Windows pinned awake.
func newWSLBridge(helper string) Inhibitor {
	return newProcInhibitor(spec{
		Name:       "wsl-bridge",
		Lifetime:   "helper's stdin: hv's death closes the write end, hv-awake sees EOF and clears ES_CONTINUOUS",
		StartGrace: defaultStartGrace,
		// A helper that will not run, or that runs and dies, is the same
		// operator problem as no helper at all: say so with the fix attached.
		Degrade: func(err error) error {
			return &DegradedError{
				Mechanism:  "wsl-bridge",
				Limitation: "the Windows helper did not stay running, so nothing is holding Windows awake: " + err.Error(),
				Fix:        wslFix,
			}
		},
		Build: func(reason string) (*exec.Cmd, io.Closer, error) {
			if _, err := os.Stat(helper); err != nil {
				return nil, nil, &DegradedError{
					Mechanism:  "wsl-bridge",
					Limitation: fmt.Sprintf("Windows helper %q is not executable from here: %v", helper, err),
					Fix:        wslFix,
				}
			}
			r, w, err := os.Pipe()
			if err != nil {
				return nil, nil, fmt.Errorf("awake: wsl-bridge: pipe: %w", err)
			}
			cmd := exec.Command(helper, "hold", "--reason="+reason)
			cmd.Stdin = r
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
			return cmd, pipeCloser{r: r, w: w}, nil
		},
	})
}
