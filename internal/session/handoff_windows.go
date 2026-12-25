//go:build windows

package session

// handoff_windows.go is the successor's side of a Windows upgrade: reading the
// handoff from the pipe the predecessor passed, and the two-phase commit that
// decides who owns the panes. The predecessor's side is internal/daemon's
// upgrade_windows.go, and the two must be read together.
//
// The protocol, over two anonymous pipes the predecessor created:
//
//	predecessor → successor   uint32 length (little endian), then the handoff
//	successor → predecessor   'A' adopted every live pane | 'N' refused
//	predecessor → successor   'G' I have stopped and am exiting
//
// Until 'G' the predecessor still owns every pane: its pumps are fenced, not
// gone, and it can resume them. So the successor adopts with its pumps GATED
// (adoptGate) and starts reading output only after 'G'. Anything short of 'G'
// — a refusal, a timeout, the predecessor dying — ends with the successor
// exiting without touching the panes ([ErrHandoffAbandoned]), which closes its
// duplicates of the handles and leaves the predecessor's untouched.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// HandoffPipeEnv carries the two inherited pipe handles, "read,write", to the
// successor. HandoffPIDEnv carries the predecessor's pid.
const HandoffPipeEnv = "HV_HANDOFF_PIPE"

// Handoff protocol bytes.
const (
	HandoffAdopted byte = 'A'
	HandoffRefused byte = 'N'
	HandoffGo      byte = 'G'
)

// MaxHandoffBytes caps the handoff the successor will read. A handoff is
// layouts plus grids; this is far past any real one and exists so that a
// corrupt length cannot make the successor allocate without bound.
const MaxHandoffBytes = 256 << 20

// HandoffGoTimeout bounds how long the successor waits for 'G' after saying
// 'A'. The predecessor sends it at once; the budget is for a loaded machine.
var HandoffGoTimeout = 60 * time.Second

// adoptGate holds the output pumps of adopted panes until 'G'. Nil when this
// process was not handed anything.
var adoptGate chan struct{}

// winHandoff is the state between receiveHandoff and commitAdoption.
type winHandoff struct {
	rd, wr      windows.Handle
	predecessor int
	live, dead  int
}

var pendingWinHandoff *winHandoff

// receiveHandoff reads the handoff a predecessor daemon wrote, if this
// process was started by one.
func receiveHandoff() (*Handoff, error) {
	v, ok := os.LookupEnv(HandoffPipeEnv)
	pidStr := os.Getenv(HandoffPIDEnv)
	// Unset first, before anything can fail, for the reason handoffFromEnv
	// gives: these must never reach a pane's environment.
	_ = os.Unsetenv(HandoffPipeEnv)
	_ = os.Unsetenv(HandoffPIDEnv)
	if !ok || v == "" {
		return nil, ErrNoHandoff
	}
	rs, ws, found := strings.Cut(v, ",")
	rd, err1 := strconv.ParseUint(rs, 10, 64)
	wr, err2 := strconv.ParseUint(ws, 10, 64)
	pred, err3 := strconv.Atoi(pidStr)
	if !found || err1 != nil || err2 != nil || err3 != nil || rd == 0 || wr == 0 {
		return nil, fmt.Errorf("session: %s=%q / %s=%q is not a handoff", HandoffPipeEnv, v, HandoffPIDEnv, pidStr)
	}
	st := &winHandoff{rd: windows.Handle(uintptr(rd)), wr: windows.Handle(uintptr(wr)), predecessor: pred}
	pendingWinHandoff = st

	var n [4]byte
	if _, err := io.ReadFull(handleReader(st.rd), n[:]); err != nil {
		return nil, fmt.Errorf("session: read handoff: %w", err)
	}
	size := binary.LittleEndian.Uint32(n[:])
	if size == 0 || size > MaxHandoffBytes {
		return nil, fmt.Errorf("session: read handoff: implausible length %d", size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(handleReader(st.rd), b); err != nil {
		return nil, fmt.Errorf("session: read handoff: %w", err)
	}
	h, err := DecodeHandoff(b)
	if err != nil {
		return nil, err
	}
	// The handles in it are values in ONE process. Adopting them anywhere
	// else would attach panes to whatever those numbers name there.
	if h.Successor != os.Getpid() || h.PID != pred {
		return nil, fmt.Errorf("%w: prepared by %d for %d; this is %d, started by %d",
			ErrHandoffForeign, h.PID, h.Successor, os.Getpid(), pred)
	}
	for _, s := range h.Sessions {
		for _, p := range s.Panes {
			switch {
			case p.Exited:
				st.dead++
			case p.Live():
				st.live++
			}
		}
	}
	adoptGate = make(chan struct{})
	return h, nil
}

// commitAdoption is the successor's half of the two-phase commit.
//
// It says 'A' only when EVERY live pane was adopted. A partial adoption is
// refused as a whole, because the predecessor's exit would otherwise end the
// agents this process failed to adopt — the very loss the upgrade exists to
// prevent — and the predecessor can keep all of them instead.
func commitAdoption(_ *Handoff, rep AdoptReport, adoptErr error) error {
	st := pendingWinHandoff
	if st == nil {
		return nil
	}
	pendingWinHandoff = nil
	defer func() {
		_ = windows.CloseHandle(st.rd)
		_ = windows.CloseHandle(st.wr)
	}()
	refuse := func(why string) error {
		_, _ = handleWriter(st.wr).Write([]byte{HandoffRefused})
		return fmt.Errorf("%w: %s", ErrHandoffAbandoned, why)
	}
	switch {
	case adoptErr != nil:
		return refuse(adoptErr.Error())
	case !rep.Adopted:
		return refuse("nothing was adopted")
	case rep.Panes != st.live || rep.Dead != st.dead:
		return refuse(fmt.Sprintf("adopted %d of %d live and %d of %d dead pane(s): %s",
			rep.Panes, st.live, rep.Dead, st.dead, strings.Join(rep.Problems, "; ")))
	}
	if _, err := handleWriter(st.wr).Write([]byte{HandoffAdopted}); err != nil {
		return fmt.Errorf("%w: tell the previous daemon: %v", ErrHandoffAbandoned, err)
	}

	got := make(chan byte, 1)
	go func() {
		var b [1]byte
		if _, err := io.ReadFull(handleReader(st.rd), b[:]); err != nil {
			got <- 0
			return
		}
		got <- b[0]
	}()
	select {
	case b := <-got:
		if b != HandoffGo {
			return fmt.Errorf("%w: the previous daemon did not let go", ErrHandoffAbandoned)
		}
	case <-time.After(HandoffGoTimeout):
		return fmt.Errorf("%w: no word from the previous daemon in %s", ErrHandoffAbandoned, HandoffGoTimeout)
	}

	// From here this process owns the panes. Wait for the predecessor to be
	// gone, so its control pipe is free when the daemon binds its own.
	if p, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(st.predecessor)); err == nil {
		_, _ = windows.WaitForSingleObject(p, uint32(HandoffGoTimeout.Milliseconds()))
		_ = windows.CloseHandle(p)
	}
	close(adoptGate)
	return nil
}

type handleReader windows.Handle

func (h handleReader) Read(b []byte) (int, error) {
	var n uint32
	err := windows.ReadFile(windows.Handle(h), b, &n, nil)
	if n == 0 && (err == nil || errors.Is(err, windows.ERROR_BROKEN_PIPE)) {
		return 0, io.EOF
	}
	return int(n), err
}
