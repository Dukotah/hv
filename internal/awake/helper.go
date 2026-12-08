package awake

import (
	"context"
	"fmt"
	"io"
)

// RunHelper is the body of the standalone keep-awake helper (cmd/hv-awake). It
// takes the hold, reports it on out, and holds it until EITHER stdin reaches
// EOF or ctx is cancelled — then releases and returns.
//
// Binding the hold to stdin rather than to a PID file or a timeout is the whole
// safety design. hv launches the helper with a pipe; when hv exits for any
// reason, including `kill -9`, the kernel closes the write end, this function
// sees EOF, and the hold is dropped. A helper that outlived its parent and kept
// a laptop awake forever would be a worse bug than the suspend it was built to
// prevent, so nothing here waits on anything hv has to remember to clean up.
//
// The stdin watcher is a goroutine blocked in a read. If RunHelper returns
// because ctx was cancelled while stdin is still open, that goroutine outlives
// the call until the fd closes. That is deliberate and safe for its one real
// caller — RunHelper is the entire body of a process that is exiting — but it
// is why RunHelper is not a thing to call repeatedly inside a long-lived
// daemon. The daemon uses [Manager] instead.
//
// RunHelper returns the acquire error unchanged, [*DegradedError] included, so
// the helper's exit status can distinguish "could not hold" from "held and then
// asked to stop".
func RunHelper(ctx context.Context, cfg Config, stdin io.Reader, out io.Writer) error {
	return runHelperWith(ctx, New(cfg), cfg.reason(), stdin, out)
}

// runHelperWith is RunHelper over an injected Inhibitor, so the lifetime logic
// is tested against [Fake] instead of against this machine's power state.
func runHelperWith(ctx context.Context, inh Inhibitor, reason string, stdin io.Reader, out io.Writer) error {
	// Cancelled before we started: take no hold at all. Acquiring and then
	// immediately releasing would flicker a real Windows execution request.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := inh.Acquire(reason); err != nil {
		return err
	}
	// A failed release has nowhere useful to go: the helper is exiting, and the
	// OS drops a process's execution request when it exits anyway.
	defer func() { _ = inh.Release() }()

	if out != nil {
		fmt.Fprintf(out, "hv-awake: holding via %s (%s)\n", inh.Name(), reason)
	}

	eof := make(chan struct{})
	go func() {
		defer close(eof)
		if stdin != nil {
			_, _ = io.Copy(io.Discard, stdin)
		} else {
			// No stdin to watch: the only exit is ctx. Block forever here rather
			// than returning immediately, which would release the hold at once.
			<-ctx.Done()
		}
	}()

	select {
	case <-eof:
	case <-ctx.Done():
	}
	if out != nil {
		fmt.Fprintf(out, "hv-awake: released %s\n", inh.Name())
	}
	return nil
}
