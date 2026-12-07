//go:build windows

package awake

import (
	"fmt"
	"runtime"
	"sync"

	"golang.org/x/sys/windows"
)

// The Win32 flags for SetThreadExecutionState, declared locally the way
// internal/platform/proc_windows.go declares its own constants.
//
//	ES_CONTINUOUS (0x80000000)
//	    The state stays in effect until it is changed again. WITHOUT this flag
//	    the call is a one-shot "reset the idle timer now", which is useless to
//	    us: we need a continuous hold that shows up in `powercfg /requests` and
//	    stays there for the life of the agent run.
//
//	ES_SYSTEM_REQUIRED (0x00000001)
//	    Keep the SYSTEM awake. This is the one that stops Modern Standby
//	    suspending the machine while agents are working.
//
//	ES_AWAYMODE_REQUIRED (0x00000040)
//	    Away Mode: when the user closes the lid or presses power, the machine
//	    keeps running with the display and audio off instead of entering S3/S4.
//	    This is specifically what makes "agents keep running with the lid shut"
//	    true rather than approximately true. It is ignored on systems that do
//	    not support it, which is safe — the ES_SYSTEM_REQUIRED hold still
//	    applies there.
//
// ES_DISPLAY_REQUIRED (0x00000002) is DELIBERATELY ABSENT. We want the system
// kept awake, not the screen kept on; burning a laptop display all night is not
// part of the ask.
const (
	esSystemRequired   = 0x00000001
	esAwaymodeRequired = 0x00000040
	esContinuous       = 0x80000000
)

var (
	kernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	procSetThreadExecState    = kernel32.NewProc("SetThreadExecutionState")
	errSetThreadExecStateFail = fmt.Errorf("awake: SetThreadExecutionState returned 0")
)

// winInhibitor holds the execution state on a DEDICATED, LOCKED OS THREAD.
//
// That is not decoration. SetThreadExecutionState is per-thread: the continuous
// state belongs to the thread that set it and is cleared when that thread
// exits. A Go goroutine can be migrated between OS threads at any scheduling
// point, so setting the state from an ordinary goroutine would attach the hold
// to whatever thread happened to run that line, and it could evaporate without
// warning. runtime.LockOSThread pins one thread for the whole lifetime of the
// hold, and the hold is cleared on that same thread before it is unlocked.
type winInhibitor struct {
	mu   sync.Mutex
	stop chan struct{}
	done chan struct{}
	held bool
}

func newInhibitor(cfg Config) Inhibitor { return &winInhibitor{} }

func (w *winInhibitor) Name() string { return "SetThreadExecutionState" }

// Acquire takes the continuous hold. Idempotent.
func (w *winInhibitor) Acquire(reason string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.held {
		return nil
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	res := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		if err := setExecState(esContinuous | esSystemRequired | esAwaymodeRequired); err != nil {
			res <- err
			return
		}
		res <- nil
		<-stop
		// Clear back to a plain continuous state with no requirements, which is
		// the documented way to drop the hold. Best effort: if this fails the
		// process is on its way out and Windows clears the request when the
		// process dies anyway.
		_ = setExecState(esContinuous)
	}()
	if err := <-res; err != nil {
		close(stop)
		<-done
		return err
	}
	w.stop, w.done, w.held = stop, done, true
	return nil
}

// Release drops the hold. Idempotent and safe to call twice.
func (w *winInhibitor) Release() error {
	w.mu.Lock()
	stop, done := w.stop, w.done
	w.stop, w.done, w.held = nil, nil, false
	w.mu.Unlock()
	if stop == nil {
		return nil
	}
	close(stop)
	<-done
	return nil
}

func (w *winInhibitor) Held() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.held
}

// setExecState calls SetThreadExecutionState, which returns the PREVIOUS state
// on success and 0 on failure.
func setExecState(flags uint32) error {
	if err := procSetThreadExecState.Find(); err != nil {
		return fmt.Errorf("awake: SetThreadExecutionState unavailable: %w", err)
	}
	r, _, e := procSetThreadExecState.Call(uintptr(flags))
	if r == 0 {
		if e != nil && e != windows.ERROR_SUCCESS {
			return fmt.Errorf("%w: %v", errSetThreadExecStateFail, e)
		}
		return errSetThreadExecStateFail
	}
	return nil
}
