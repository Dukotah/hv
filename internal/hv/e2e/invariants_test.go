package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/session"
)

// This file holds the two invariants the whole phase lives or dies on, attacked
// directly rather than inferred from a passing stack.
//
// The flagship test already proves a pane survives a client DROPPING DEAD. That
// is one of the three ways a client can go away that session.go's package
// comment names; the other two are a detach (covered by the sizing test) and
// "shutting the server down", which nothing in this package exercised. So the
// first test here shuts a real daemon down under a live pane and then goes
// looking for the corpse.
//
// The wedged-client test proves no SOCKET can stall the fan-out — but in both
// flavours the daemon DROPPED the wedge, so what it actually proved is that a
// bounded write deadline works. It says nothing about a subscriber that cannot
// be dropped because it is not a socket at all: an in-process renderer, the
// Console, a handler goroutine parked in a scheduler. That is the subscriber the
// Manager contract is written about, and the second test here is it.

// TestAPaneSurvivesTheDaemonServerShuttingDown is the third limb of "a pane
// outlives its clients".
//
// Shutdown is the dangerous one: a server tearing itself down is the most
// natural place in the whole design to also tear down the sessions it was
// serving, and doing so would be invisible to every other test here, because
// every other test ends with the server shutting down anyway — after the
// assertions.
func TestAPaneSurvivesTheDaemonServerShuttingDown(t *testing.T) {
	eachFlavour(t, func(t *testing.T, f flavour) {
		// Keeps printing, so "still alive" can be proved by new bytes rather
		// than by a bookkeeping flag that a teardown might not have updated yet.
		cmd := shellCommand(t, `i=0; while :; do i=$((i+1)); printf "alive %d\r\n" "$i"; sleep 0.2; done`)
		h := startDaemon(t, f)
		ctx, cancel := ctxOf(t, 30*time.Second)
		defer cancel()

		c := h.dial("about-to-be-orphaned")
		sess, err := c.CreateSession(ctx, daemon.SessionCreateRequest{
			Name: "survive-shutdown", Command: cmd, Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		sid, pid := sess.ID, sess.Panes[0].ID
		wantPID := sess.Panes[0].PID
		if _, err := c.Attach(ctx, daemon.AttachRequest{SessionID: sid, Cols: 80, Rows: 24}); err != nil {
			t.Fatalf("attach: %v", err)
		}
		waitForGrid(t, c, sid, pid, 20*time.Second, "the pane to print before the shutdown",
			func(rows []string, _ *pane.Snapshot) bool { return anyRowContains(rows, "alive 1") })

		// SHUT THE SERVER DOWN. Not the Manager: the thing clients talk to.
		sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer scancel()
		if err := h.srv.Shutdown(sctx); err != nil {
			t.Fatalf("server shutdown: %v", err)
		}
		// The client is gone with it, which is the point: there is now nobody
		// attached, and nobody who could be attached.
		select {
		case <-c.Done():
		case <-time.After(5 * time.Second):
			t.Error("the client's connection outlived the server's Shutdown")
		}
		// Long enough for a teardown racing the shutdown to land.
		time.Sleep(1500 * time.Millisecond)

		// The Manager is the only remaining door, so the assertions go through
		// it. A session.list is not available any more by construction.
		info, err := h.m.Get(context.Background(), session.ID(sid))
		if err != nil {
			t.Fatalf("the SESSION is gone after the server shut down. A pane outliving the server is why "+
				"hv is a daemon: a user restarting the front end must not lose a running agent. Get: %v", err)
		}
		if len(info.Panes) != 1 {
			t.Fatalf("the session has %d panes after the server shut down, want 1: %+v", len(info.Panes), info.Panes)
		}
		p := info.Panes[0]
		if p.Exited {
			t.Fatalf("the pane EXITED when the server shut down (exitErr %q)", p.ExitErr)
		}
		if p.Pid != wantPID {
			t.Errorf("the pane's pid changed from %d to %d across the shutdown", wantPID, p.Pid)
		}

		// Still RUNNING, not merely still listed: it has to emit new bytes.
		before := managerRows(t, h, sid, pid)
		deadline := time.Now().Add(15 * time.Second)
		for {
			if !sameRows(before, managerRows(t, h, sid, pid)) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the pane is listed as running after the server shut down but produced no new "+
					"output in 15s, so it is a corpse with a flag on it:%s", dumpGrid(before))
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
}

// managerRows renders a pane straight off the Manager, for the part of a test
// where there is deliberately no server left to ask.
func managerRows(t *testing.T, h *harness, sid, pid string) []string {
	t.Helper()
	enc, err := h.m.Snapshot(context.Background(), session.ID(sid), session.PaneID(pid), -1)
	if err != nil {
		t.Fatalf("Manager.Snapshot after the shutdown: %v", err)
	}
	snap, err := pane.DecodeSnapshot(enc)
	if err != nil {
		t.Fatalf("decoding the Manager's snapshot: %v", err)
	}
	return snapshotRows(snap)
}

// TestADeafSubscriberStallsNeitherThePaneNorTheOtherSubscriber attacks the
// no-backpressure rule at the seam it is written about.
//
// One subscriber never reads its channel: not slowly, never. It cannot be
// dropped, timed out or disconnected, because it is not a connection — it is a
// goroutine that went away, which is what an in-process renderer looks like the
// moment it blocks on anything. If the Manager's fan-out has one unbuffered
// channel, one send without a default, or one lock held across a send, the
// pane's output pump parks behind it and the user's agent freezes.
//
// Three things are asserted: the healthy subscriber keeps receiving, the pane
// keeps producing, and the deaf subscriber is TOLD it lost events rather than
// left believing its stale grid is current.
func TestADeafSubscriberStallsNeitherThePaneNorTheOtherSubscriber(t *testing.T) {
	eachFlavour(t, func(t *testing.T, f flavour) {
		// Enough output to overflow any sane subscriber buffer in well under a
		// second, then stay alive so the pane can be inspected afterwards.
		cmd := shellCommand(t, `i=0; while [ $i -lt 400000 ]; do echo "flood $i and the pane is still running"; i=$((i+1)); done; `+
			`while :; do echo "after the flood the pane is still running"; sleep 0.2; done`)
		h := startDaemon(t, f)
		ctx, cancel := ctxOf(t, 60*time.Second)
		defer cancel()

		c := h.dial("observer")
		sess, err := c.CreateSession(ctx, daemon.SessionCreateRequest{
			Name: "deaf", Command: cmd, Cols: 100, Rows: 30,
		})
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		sid, pid := sess.ID, sess.Panes[0].ID

		// The deaf subscriber. Subscribed first, so it is ahead of the healthy
		// one in whatever order the fan-out iterates: if the implementation
		// blocks, it blocks before the healthy subscriber is ever reached.
		deaf, cancelDeaf, err := h.m.Subscribe(context.Background(), session.ID(sid))
		if err != nil {
			t.Fatalf("Subscribe (deaf): %v", err)
		}
		defer cancelDeaf()
		healthy, cancelHealthy, err := h.m.Subscribe(context.Background(), session.ID(sid))
		if err != nil {
			t.Fatalf("Subscribe (healthy): %v", err)
		}
		defer cancelHealthy()

		// Read NOTHING from deaf for the whole window, and everything from
		// healthy.
		var got, outputs int
		end := time.After(6 * time.Second)
	drain:
		for {
			select {
			case ev, ok := <-healthy:
				if !ok {
					t.Fatal("the healthy subscriber's channel closed while the pane was still running")
				}
				got++
				if ev.Kind == session.EventPaneOutput {
					outputs++
				}
			case <-end:
				break drain
			}
		}
		if outputs == 0 {
			t.Fatalf("the healthy subscriber received %d events and NO pane output in 6s while another "+
				"subscriber was deaf: the fan-out is being stalled by a subscriber that never reads", got)
		}

		// The pane itself: alive, and still producing.
		p := paneOf(t, c, sid, pid)
		if p.Exited {
			t.Fatal("the pane exited while a subscriber was deaf")
		}
		rowsA, _ := clientGrid(t, c, sid, pid)
		waitForGrid(t, c, sid, pid, 20*time.Second,
			"the pane to produce NEW output while a subscriber is still deaf",
			func(rows []string, _ *pane.Snapshot) bool { return !sameRows(rows, rowsA) })

		// And the deaf subscriber must be TOLD, the moment it can be told
		// anything at all. While its channel is full there is physically nowhere
		// to put the marker, so the claim worth testing is the one a recovering
		// client depends on: once it starts reading again, the FIRST thing it
		// learns is that there is a gap behind it — before it is handed any more
		// bytes it would otherwise paint onto a stale grid.
		deafEvents := 0
		for {
			select {
			case ev, ok := <-deaf:
				if !ok {
					t.Fatal("the deaf subscriber's channel was CLOSED; dropping a slow subscriber's events " +
						"is the contract, ending its subscription behind its back is not")
				}
				deafEvents++
				if deafEvents > 200000 {
					t.Fatal("the deaf subscriber's channel is unbounded; a subscriber nobody reads is a " +
						"memory leak with a timer on it")
				}
				if ev.Kind == session.EventResync {
					// It was already in the buffer: the gap opened and closed
					// while it was still being read. Also fine.
					t.Logf("the deaf subscriber had %d events buffered and found its resync marker in them; "+
						"the healthy one got %d events (%d output) while it was deaf", deafEvents, got, outputs)
					return
				}
				continue
			default:
			}
			break
		}
		t.Logf("the deaf subscriber had %d events buffered; the healthy one got %d events (%d output) "+
			"while it was deaf", deafEvents, got, outputs)
		resyncDeadline := time.After(25 * time.Second)
		for {
			select {
			case ev, ok := <-deaf:
				if !ok {
					t.Fatal("the deaf subscriber's channel closed before it was told about the gap")
				}
				if ev.Kind == session.EventResync {
					return
				}
				if ev.Kind == session.EventPaneOutput {
					t.Fatalf("the recovered subscriber was handed pane OUTPUT (%q) before it was told it "+
						"had lost events. It will paint those bytes onto a grid that is missing %d+ "+
						"events' worth of history and believe the result. Manager.Subscribe's contract is "+
						"to drop AND tell: one resync marker per gap, in order, ahead of the bytes on the "+
						"far side of it.", ev.Kind, deafEvents)
				}
			case <-resyncDeadline:
				t.Fatalf("the subscriber lost events (%d buffered, the healthy one saw %d) and was never "+
					"told, through 25s of further output. A client that is never told repaints nothing "+
					"and shows a stale grid for the rest of the session.", deafEvents, outputs)
			}
		}
	})
}
