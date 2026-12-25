//go:build !windows

package session

// These are the tests that need a real PTY and a real child, because the thing
// under test is a file descriptor and a process. They are the reason the fence
// in handoff.go can be claimed rather than merely asserted.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/unix"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/pane"
)

// newPTYMux returns a Mux whose panes own their PTYs, as `hv daemon`'s does.
func newPTYMux(t *testing.T) *Mux {
	t.Helper()
	m := NewWithOptions(Options{Start: startPTYRunner, ExitDrain: 50 * time.Millisecond})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Kill, then Close: Mux.Close deliberately does not end panes, so a
		// test that only closed would leave `sleep` children behind.
		if infos, err := m.List(ctx); err == nil {
			for _, in := range infos {
				_ = m.Kill(ctx, in.ID)
			}
		}
		_ = m.Close()
	})
	return m
}

func cloexecSet(t *testing.T, f *os.File) bool {
	t.Helper()
	sc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var set bool
	if err := sc.Control(func(fd uintptr) {
		flags, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
		if err != nil {
			t.Errorf("F_GETFD: %v", err)
			return
		}
		set = flags&unix.FD_CLOEXEC != 0
	}); err != nil {
		t.Fatal(err)
	}
	return set
}

func paneGrid(t *testing.T, m *Mux, id ID, p PaneID) string {
	t.Helper()
	b, err := m.Snapshot(context.Background(), id, p, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return gridText(t, b)
}

// TestPrepareHandoffFencesOutputBeforeSnapshottingAndLosesNothing is the
// correctness heart of the whole mechanism.
//
// Terminal bytes are not idempotent, so the handoff has exactly two failure
// modes worth testing: a byte the old image consumed and did not record (a gap
// the new image can never fill), and a byte recorded twice (a grid corrupted by
// its own history). This test pins both halves of the fence that prevents them:
//
//  1. While fenced, output the program produces does NOT reach the grid — so
//     the snapshot taken after the fence cannot be overtaken by a pump that is
//     still consuming, which is the gap case.
//  2. Resuming recovers exactly those bytes — so nothing was consumed and
//     dropped on the floor. The kernel's PTY buffer held them, which is also
//     precisely why an exec can hand them to the new image unread.
func TestPrepareHandoffFencesOutputBeforeSnapshottingAndLosesNothing(t *testing.T) {
	m := newPTYMux(t)
	ctx := context.Background()

	info, err := m.Create(ctx, CreateSpec{
		Name: "work", Cols: 80, Rows: 24, Origin: "up:/work/hv.json",
		First: &PaneSpec{Command: []string{"/bin/sh", "-c", "printf 'FENCEME\\n'; sleep 60"}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	pid := info.Panes[0].ID
	childPID := info.Panes[0].Pid
	if childPID <= 0 {
		t.Fatalf("pane has no child pid: %+v", info.Panes[0])
	}
	waitFor(t, "the program's first output", func() bool {
		return strings.Contains(paneGrid(t, m, info.ID, pid), "FENCEME")
	})

	h, files, err := m.PrepareHandoff()
	if err != nil {
		t.Fatalf("PrepareHandoff: %v", err)
	}
	if len(h.Sessions) != 1 || len(h.Sessions[0].Panes) != 1 {
		t.Fatalf("handoff = %d session(s), want 1 with 1 pane", len(h.Sessions))
	}
	if got := h.Sessions[0].Origin; got != "up:/work/hv.json" {
		t.Fatalf("handoff origin = %q: a session hv up started would not be found by hv down after hv upgrade", got)
	}
	hp := h.Sessions[0].Panes[0]
	if hp.PID != childPID {
		t.Fatalf("handoff pane pid = %d, want the live child %d", hp.PID, childPID)
	}
	if hp.MasterFD <= 2 {
		t.Fatalf("handoff pane master fd = %d, want a real inherited descriptor", hp.MasterFD)
	}
	if !strings.Contains(gridText(t, hp.Snapshot), "FENCEME") {
		t.Fatalf("the snapshot in the handoff lost the grid:\n%s", gridText(t, hp.Snapshot))
	}
	if len(files) == 0 {
		t.Fatal("PrepareHandoff returned no files to keep open; the exec would hand over closed descriptors")
	}
	for _, f := range files {
		if cloexecSet(t, f) {
			t.Fatalf("%s is still close-on-exec, so the new image would not inherit it", f.Name())
		}
	}

	// A pane started now is a pane the new image has never heard of, and its
	// PTY would be handed to nobody.
	if _, err := m.NewPane(ctx, info.ID, PaneSpec{Command: []string{"/bin/sh"}}); !errors.Is(err, ErrHandoffInProgress) {
		t.Fatalf("NewPane during a handoff = %v, want ErrHandoffInProgress", err)
	}

	// Half one: fenced means fenced. The terminal line discipline echoes what
	// we write, so these bytes really are waiting on the master.
	if err := m.Write(ctx, info.ID, pid, []byte("WHILEFENCED\r")); err != nil {
		t.Fatalf("write: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	if got := paneGrid(t, m, info.ID, pid); strings.Contains(got, "WHILEFENCED") {
		t.Fatalf("output reached the grid while the pane was fenced, so a snapshot taken at the fence can be overtaken:\n%s", got)
	}

	// Half two: and nothing was lost. Those bytes are in the kernel's PTY
	// buffer, which is exactly what an exec hands to the next image.
	if err := m.AbortHandoff(); err != nil {
		t.Fatalf("AbortHandoff: %v", err)
	}
	waitFor(t, "the fenced output to arrive after resuming", func() bool {
		return strings.Contains(paneGrid(t, m, info.ID, pid), "WHILEFENCED")
	})
	for _, f := range files {
		if !cloexecSet(t, f) {
			t.Fatalf("%s is still inheritable after an aborted handoff; every pane's terminal would leak into the next agent started", f.Name())
		}
	}
	if m.HandoffPending() {
		t.Fatal("the Mux still reports a pending handoff after aborting")
	}
}

// TestPrepareHandoffRefusesAPaneWhoseRunnerDoesNotOwnItsPty.
//
// A pane started by pane.Start can be snapshotted but not fenced: its pump is
// an io.Copy over a descriptor the package does not expose, and the only thing
// that stops it is killing the child. Handing such a pane over would mean
// snapshotting it while it is still consuming and losing whatever it read
// between the snapshot and the exec. Naming it is the only honest answer; the
// alternative is a silent gap in the user's grid.
func TestPrepareHandoffRefusesAPaneWhoseRunnerDoesNotOwnItsPty(t *testing.T) {
	m, _ := newFakeMux(t)
	ctx := context.Background()
	if _, err := m.Create(ctx, CreateSpec{Name: "work", First: &PaneSpec{Command: []string{"agent"}}}); err != nil {
		t.Fatal(err)
	}
	_, _, err := m.PrepareHandoff()
	if !errors.Is(err, ErrNotHandoffCapable) {
		t.Fatalf("PrepareHandoff with a non-PTY runner = %v, want ErrNotHandoffCapable", err)
	}
	// And the refusal must leave the Mux working, not quiesced.
	if m.HandoffPending() {
		t.Fatal("a refused handoff left the Mux quiesced; its panes would be silent for the rest of the daemon's life")
	}
	if _, err := m.NewPane(ctx, "s1", PaneSpec{Command: []string{"agent"}}); err != nil {
		t.Fatalf("the Mux is unusable after a refused handoff: %v", err)
	}
}

// TestAnAdoptedPtyMasterCanStillBeFenced is the second-upgrade regression.
//
// os.NewFile only registers a descriptor with the runtime poller if it already
// carries O_NONBLOCK, and a descriptor outside the poller rejects
// SetReadDeadline — which is the fence. Without the SetNonblock in adoptFile,
// the FIRST upgrade works and every upgrade after it cannot fence, so the
// second one would snapshot a pane that is still consuming and eat whatever it
// read next. The second assertion below records the trap itself, so that
// anyone who "simplifies" adoptFile back to a bare os.NewFile sees why.
func TestAnAdoptedPtyMasterCanStillBeFenced(t *testing.T) {
	pty, err := xpty.NewUnixPty(80, 24)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pty.Close() })

	num, err := inheritable(pty.Master())
	if err != nil {
		t.Fatalf("inheritable: %v", err)
	}
	// dup so this test owns a descriptor it can close, exactly as an inherited
	// one is owned by the new image.
	dup, err := syscall.Dup(num)
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := adoptFile(dup, "adopted")
	if err != nil {
		t.Fatalf("adoptFile: %v", err)
	}
	t.Cleanup(func() { _ = adopted.Close() })

	if err := adopted.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("an adopted master cannot be fenced: %v (a second upgrade would silently lose output)", err)
	}
	buf := make([]byte, 16)
	if _, err := adopted.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after arming the fence = %v, want ErrDeadlineExceeded", err)
	}

	// The trap, recorded: a plain os.NewFile over the same kind of descriptor
	// cannot be fenced at all.
	plainFD, err := syscall.Dup(num)
	if err != nil {
		t.Fatal(err)
	}
	plain := os.NewFile(uintptr(plainFD), "plain")
	t.Cleanup(func() { _ = plain.Close() })
	if err := plain.SetReadDeadline(time.Now()); err == nil {
		t.Skip("this Go runtime polls a plain os.NewFile descriptor; adoptFile's SetNonblock is now belt-and-braces rather than load-bearing")
	}
}

// TestAPaneTheOldImageAlreadyReapedDoesNotWedgeTheNewOne.
//
// There is a real window between a handoff being written and the exec landing,
// and a pane can die inside it — in which case the OLD image's reaper took the
// status and the new image's wait4 gets ECHILD. The new image must then report
// an honest "it exited, status unknown" and carry on. The failure this guards
// against is worse than a wrong status: a pane whose reaper never completes
// leaves the pane permanently "running", so nothing ever publishes its exit and
// a console shows a live agent that is gone.
func TestAPaneTheOldImageAlreadyReapedDoesNotWedgeTheNewOne(t *testing.T) {
	// A pid that is ours and already reaped: wait4 answers ECHILD for it.
	// "true" from PATH, not /bin/true: macOS has only /usr/bin/true.
	done := exec.Command("true")
	if err := done.Start(); err != nil {
		t.Fatal(err)
	}
	reapedPID := done.Process.Pid
	if err := done.Wait(); err != nil {
		t.Fatal(err)
	}

	pty, err := xpty.NewUnixPty(80, 24)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pty.Close() })
	num, err := inheritable(pty.Master())
	if err != nil {
		t.Fatal(err)
	}
	dup, err := syscall.Dup(num)
	if err != nil {
		t.Fatal(err)
	}

	set := layout.NewSet("main", layout.DefaultConstraints)
	if err := set.Active().Tree.Add("s1.p1", layout.Columns); err != nil {
		t.Fatal(err)
	}
	doc, err := set.Encode()
	if err != nil {
		t.Fatal(err)
	}

	m := NewWithOptions(Options{Start: startPTYRunner, ExitDrain: 20 * time.Millisecond})
	t.Cleanup(func() { _ = m.Close() })
	rep, err := m.Adopt(&Handoff{
		Version: HandoffVersion, PID: os.Getpid(),
		Sessions: []HandoffSession{{
			ID: "s1", Name: "work", BaseCols: 80, BaseRows: 24, Layout: doc, NextPane: 1,
			Panes: []HandoffPane{{
				ID: "s1.p1", Command: []string{"/bin/sh"}, Cols: 80, Rows: 24,
				PID: reapedPID, MasterFD: dup,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if rep.Sessions != 1 {
		t.Fatalf("report = %+v, want the session adopted anyway", rep)
	}

	ctx := context.Background()
	var last PaneInfo
	waitFor(t, "the adopted pane to be reported as exited", func() bool {
		in, err := m.Get(ctx, "s1")
		if err != nil || len(in.Panes) != 1 {
			return false
		}
		last = in.Panes[0]
		return last.Exited
	})
	if last.ExitCode != -1 {
		t.Fatalf("ExitCode = %d, want -1: there is no status to report and 0 would claim success", last.ExitCode)
	}
	if !strings.Contains(last.ExitErr, "previous process image") {
		t.Fatalf("ExitErr = %q, want it to say the previous image reaped the child", last.ExitErr)
	}
	// Still serving: the whole point is that one unlucky pane does not take the
	// daemon with it.
	if _, err := m.List(ctx); err != nil {
		t.Fatalf("the Mux is wedged after adopting a reaped pane: %v", err)
	}
	if err := m.Kill(ctx, "s1"); err != nil {
		t.Fatalf("Kill after adopting a reaped pane: %v", err)
	}
}

// TestAdoptedPanesAreStillOneSourceOfTruth: a pane that cannot be adopted must
// also leave the layout, or the tree claims a leaf the pane table does not
// have — the exact second source of truth mux.go is built to make impossible.
func TestAdoptedPanesAreStillOneSourceOfTruth(t *testing.T) {
	set := layout.NewSet("main", layout.DefaultConstraints)
	tree := set.Active().Tree
	if err := tree.Add("s1.p1", layout.Columns); err != nil {
		t.Fatal(err)
	}
	if err := tree.Split("s1.p1", layout.Columns, "s1.p2"); err != nil {
		t.Fatal(err)
	}
	doc, err := set.Encode()
	if err != nil {
		t.Fatal(err)
	}
	vt := pane.NewVT(80, 24, 0)
	snap, err := vt.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := pane.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	_ = vt.Close()

	m := New()
	t.Cleanup(func() { _ = m.Close() })
	rep, err := m.Adopt(&Handoff{
		Version: HandoffVersion, PID: os.Getpid(),
		Sessions: []HandoffSession{{
			ID: "s1", Name: "work", BaseCols: 80, BaseRows: 24, Layout: doc, NextPane: 2,
			Panes: []HandoffPane{
				{ID: "s1.p1", Cols: 80, Rows: 24, Exited: true, ExitCode: 0, Snapshot: enc},
				// Live, but carrying no descriptor: unadoptable.
				{ID: "s1.p2", Cols: 80, Rows: 24, PID: 1},
			},
		}},
	})
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if len(rep.Problems) != 1 {
		t.Fatalf("problems = %v, want one naming the pane that could not be adopted", rep.Problems)
	}
	in, err := m.Get(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Panes) != 1 || in.Panes[0].ID != "s1.p1" {
		t.Fatalf("panes = %+v, want only the pane that was adopted", in.Panes)
	}
	for _, leaf := range in.Panes {
		if leaf.Geometry.ID == "" {
			t.Fatalf("pane %s has no place in the tree", leaf.ID)
		}
	}
}
