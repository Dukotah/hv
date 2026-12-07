// Command hv-awake holds off system sleep and does nothing else.
//
// It exists because of a limitation hv cannot engineer around from inside WSL: a
// Linux-side inhibitor (systemd-inhibit) cannot reach Windows power management, so
// it cannot stop a Windows laptop suspending while agents work. The hold has to be
// taken by a Windows process. This is that process — build it for GOOS=windows and
// point hv at it:
//
//	GOOS=windows GOARCH=amd64 go build -o hv-awake.exe ./cmd/hv-awake
//	export HV_AWAKE_HELPER=/mnt/c/path/to/hv-awake.exe
//	hv keep-awake agents
//
// The hold is bound to STDIN, not to a PID file or a timeout: hv launches this with
// a pipe, and when hv exits for any reason — including kill -9 — the kernel closes
// the write end, stdin reaches EOF, and the hold is dropped. A helper that outlived
// its parent and kept a laptop awake forever would be a worse bug than the suspend
// it was built to prevent.
//
// It is also usable by hand: run it in a terminal and press ctrl-d, or close the
// terminal, to release.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Dukotah/hv/internal/hv/awake"
)

func main() {
	reason := flag.String("reason", "hv: agents are working", "reason recorded with the hold")
	quiet := flag.Bool("quiet", false, "do not report the hold on stdout")
	flag.Parse()

	// Signals release the hold the same way EOF does, so a terminated helper never
	// leaves a machine pinned awake.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	out := os.Stdout
	var w *os.File
	if !*quiet {
		w = out
	}

	err := awake.RunHelper(ctx, awake.Config{Reason: *reason}, os.Stdin, w)

	// A degraded result is not a crash: it means this platform cannot take the hold
	// hv asked for. Say which and why, and exit 3 so a caller can tell it apart from
	// a genuine failure.
	var deg *awake.DegradedError
	if errors.As(err, &deg) {
		fmt.Fprintf(os.Stderr, "hv-awake: %s\nfix: %s\n", deg.Limitation, deg.Fix)
		os.Exit(3)
	}
	// Cancellation is the normal way to stop: hv exited, or the user interrupted.
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "hv-awake: %v\n", err)
		os.Exit(1)
	}
}
