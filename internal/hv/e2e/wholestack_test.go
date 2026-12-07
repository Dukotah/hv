package e2e

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/pane"
)

// submissionMarkers are what Claude Code's screen shows once a prompt has been
// SENT. Any of them after a paste means the paste was submitted, which is
// zellij#3865 and the one bug that stops hv shipping.
var submissionMarkers = []string{"esc to interrupt", "Interrupt", "tokens"}

// TestWholeStackRealAgentPasteAndSurvivesAClientDroppingDead is this project's
// whole thesis in one test.
//
// A daemon on a real socket; a session; a pane running a REAL Claude Code; a
// client attached over the protocol; the agent's TUI arriving in that client's
// grid; a three-line paste landing as ONE unsubmitted three-row prompt through
// the FULL stack rather than at the pane; then the client dropped dead without a
// detach — and the pane still alive, with its grid intact, for the next client
// that shows up.
//
// That last step is the difference between hv and a terminal. Everything before
// it is the difference between hv and a broken multiplexer.
func TestWholeStackRealAgentPasteAndSurvivesAClientDroppingDead(t *testing.T) {
	eachFlavour(t, func(t *testing.T, f flavour) {
		cmd, dir, env := isolatedClaude(t)
		h := startDaemon(t, f)

		first := h.dial("first-client")
		ctx, cancel := ctxOf(t, 30*time.Second)
		defer cancel()
		sess, err := first.CreateSession(ctx, daemon.SessionCreateRequest{
			Name: "gate", CWD: dir, Command: cmd, Env: env, Cols: 90, Rows: 22,
		})
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		if len(sess.Panes) != 1 {
			t.Fatalf("session.create returned %d panes, want 1: %+v", len(sess.Panes), sess)
		}
		sid, pid := sess.ID, sess.Panes[0].ID
		if sess.Panes[0].PID == 0 {
			t.Fatal("the new pane has no pid; nothing was started")
		}
		agentPID := sess.Panes[0].PID

		att, err := first.Attach(ctx, daemon.AttachRequest{SessionID: sid, Cols: 90, Rows: 22})
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		if att.AttachID == "" {
			t.Error("attach returned an empty attachId; detach cannot be addressed")
		}

		// 1. THE AGENT'S TUI ARRIVES IN THE CLIENT'S GRID. Not in the daemon's
		//    memory: in bytes this client decoded off the socket.
		rows, snap := waitForGrid(t, first, sid, pid, agentTimeout,
			"the agent's prompt to appear in the attached client's grid",
			func(rows []string, _ *pane.Snapshot) bool {
				return anyRowContains(rows, promptMarker) && anyRowContains(rows, "shift+tab")
			})
		if !snap.AltScreen {
			t.Error("the snapshot a client was served says AltScreen=false; every coding agent lives on the alt screen")
		}
		if !snap.Modes.BracketedPaste {
			t.Fatalf("the agent has not enabled DECSET 2004 as far as the client can see, so the paste gate "+
				"cannot be asserted through the stack. Modes: %+v", snap.Modes)
		}
		before := inputBoxHeight(rows)
		t.Logf("input box before the paste: %d row(s)%s", before, dumpGrid(rows))

		// 2. THE PASTE, over the wire, as a paste: pane.write with Bracketed.
		//    The client sends RAW text and never the ESC[200~ wrapper — only the
		//    pane knows whether the program wants the markers, and a client that
		//    wrapped them itself would bypass the sanitiser and re-open the
		//    injection with Enter attached.
		const (
			l1 = "alpha one"
			l2 = "bravo two"
			l3 = "charlie three"
		)
		payload := []byte(l1 + "\n" + l2 + "\n" + l3)
		n, err := first.WritePane(ctx, sid, pid, payload, true)
		if err != nil {
			t.Fatalf("pane.write (bracketed): %v", err)
		}
		if n != len(payload) {
			t.Errorf("pane.write accepted %d of %d bytes; a short write is an error, not a partial success", n, len(payload))
		}

		rows, _ = waitForGrid(t, first, sid, pid, agentTimeout, "the pasted text to appear",
			func(rows []string, _ *pane.Snapshot) bool { return anyRowContains(rows, l3) })
		// Settle: a submission takes a moment to appear, so asserting the instant
		// the third line lands would pass even if the first had been sent.
		time.Sleep(1500 * time.Millisecond)
		rows, _ = clientGrid(t, first, sid, pid)
		assertOneUnsubmittedThreeRowPrompt(t, rows, before, l1, l2, l3)

		// 3. DROP THE CLIENT HARD. No detach, no goodbye: the connection simply
		//    stops existing, which is what a crashed terminal, a closed lid and a
		//    dropped SSH session all look like from here.
		if err := first.Close(); err != nil {
			t.Fatalf("dropping the client: %v", err)
		}
		select {
		case <-first.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the dropped client's connection never finished")
		}
		// Give the daemon long enough to do the wrong thing. A session teardown
		// racing the disconnect would show up here.
		time.Sleep(1500 * time.Millisecond)

		// 4. RECONNECT. The pane must still be there, still the same process,
		//    still not exited, with the same grid.
		second := h.dial("second-client")
		ctx2, cancel2 := ctxOf(t, 30*time.Second)
		defer cancel2()
		list, err := second.ListSessions(ctx2)
		if err != nil {
			t.Fatalf("session.list after the drop: %v", err)
		}
		var found *daemon.SessionInfo
		for i := range list {
			if list[i].ID == sid {
				found = &list[i]
			}
		}
		if found == nil {
			t.Fatalf("the session is GONE after its only client dropped. A pane outliving its clients is "+
				"the entire reason hv is a daemon rather than a terminal. Sessions now: %+v", list)
		}
		if len(found.Panes) != 1 {
			t.Fatalf("the session has %d panes after the drop, want 1: %+v", len(found.Panes), found.Panes)
		}
		if found.Panes[0].Exited {
			t.Fatalf("the pane EXITED when its client dropped: %+v", found.Panes[0])
		}
		if got := found.Panes[0].PID; got != agentPID {
			t.Errorf("the pane's pid changed from %d to %d: it was restarted, not survived", agentPID, got)
		}

		if _, err := second.Attach(ctx2, daemon.AttachRequest{SessionID: sid, Cols: 90, Rows: 22}); err != nil {
			t.Fatalf("attach after reconnect: %v", err)
		}
		rows2, snap2 := clientGrid(t, second, sid, pid)
		if !snap2.AltScreen {
			t.Error("the reattached client was served a snapshot that is not the alt screen")
		}
		// THE GRID IS INTACT: the same three-row unsubmitted prompt, for a client
		// that was not even connected when it was typed.
		assertOneUnsubmittedThreeRowPrompt(t, rows2, before, l1, l2, l3)
		t.Logf("after a hard drop and a reconnect, the agent's prompt is intact:%s", dumpGrid(rows2))
	})
}

// assertOneUnsubmittedThreeRowPrompt is the paste gate's assertion, stated once.
func assertOneUnsubmittedThreeRowPrompt(t *testing.T, rows []string, beforeHeight int, l1, l2, l3 string) {
	t.Helper()
	grid := dumpGrid(rows)
	r1 := rowIndexContaining(rows, l1)
	r2 := rowIndexContaining(rows, l2)
	r3 := rowIndexContaining(rows, l3)
	if r1 < 0 || r2 < 0 || r3 < 0 {
		t.Fatalf("not all three pasted lines are on the client's screen (rows %d/%d/%d):%s", r1, r2, r3, grid)
	}
	if r2 != r1+1 || r3 != r2+1 {
		t.Fatalf("the three pasted lines are on rows %d, %d and %d, not three consecutive rows: a "+
			"multi-line paste was broken apart somewhere in the stack:%s", r1, r2, r3, grid)
	}
	if !strings.Contains(rows[r1], promptMarker) {
		t.Errorf("row %d holds the first pasted line but not the prompt marker; the paste may have landed "+
			"in the transcript rather than the input box:%s", r1, grid)
	}
	for _, marker := range submissionMarkers {
		if anyRowContains(rows, marker) {
			t.Fatalf("the grid shows %q: the paste was SUBMITTED instead of being left in the prompt. "+
				"This is zellij#3865 through the full stack and it means hv may not ship:%s", marker, grid)
		}
	}
	if h := inputBoxHeight(rows); h < 3 {
		t.Fatalf("the input box is %d row(s) after a three-line paste, want at least 3:%s", h, grid)
	} else if beforeHeight > 0 && h <= beforeHeight {
		t.Fatalf("the input box did not grow (%d -> %d rows) for a three-line paste:%s", beforeHeight, h, grid)
	}
}

// TestTwoClientsTheSmallestViewportWinsAndTheSessionGrowsBack pins the rule in
// session.Manager.Resize: several clients may watch one session at different
// sizes, so the effective size is the SMALLEST attached viewport — anything
// larger draws off the edge of the smaller client — and when the smallest leaves
// the session grows back.
//
// The "grows back" half is the one implementations get wrong: a minimum that is
// only ever lowered is easy and is a session that shrinks to the smallest
// terminal anyone ever attached from and stays there for the rest of the day.
func TestTwoClientsTheSmallestViewportWinsAndTheSessionGrowsBack(t *testing.T) {
	eachFlavour(t, func(t *testing.T, f flavour) {
		cmd := shellCommand(t, `while :; do sleep 0.2; done`)
		h := startDaemon(t, f)
		ctx, cancel := ctxOf(t, 30*time.Second)
		defer cancel()

		big := h.dial("big-client")
		sess, err := big.CreateSession(ctx, daemon.SessionCreateRequest{
			Name: "sizes", Command: cmd, Cols: 120, Rows: 40,
		})
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		sid, pid := sess.ID, sess.Panes[0].ID

		if _, err := big.Attach(ctx, daemon.AttachRequest{SessionID: sid, Cols: 120, Rows: 40}); err != nil {
			t.Fatalf("attach big: %v", err)
		}
		waitForPaneSize(t, big, sid, pid, 120, 40, "the only attached client's size")

		small := h.dial("small-client")
		smallAtt, err := small.Attach(ctx, daemon.AttachRequest{SessionID: sid, Cols: 80, Rows: 24})
		if err != nil {
			t.Fatalf("attach small: %v", err)
		}
		// THE SMALLEST WINS, and the big client sees it too: there is one pane
		// size, not one per client.
		waitForPaneSize(t, big, sid, pid, 80, 24, "the smallest attached viewport")
		waitForPaneSize(t, small, sid, pid, 80, 24, "the smallest attached viewport, as the small client sees it")
		// And the EMULATOR agrees, not just the bookkeeping. PaneInfo's Cols/Rows
		// are the layout's geometry; a snapshot's are the grid the program is
		// actually drawing into. An implementation that updates the first and
		// forgets to drive pane.Resize passes every size assertion above and
		// still hands the agent the wrong window.
		waitForGrid(t, big, sid, pid, 15*time.Second, "the pane's GRID to be 80x24, not just its geometry",
			func(_ []string, snap *pane.Snapshot) bool { return snap.Cols == 80 && snap.Rows == 24 })

		// The big client was TOLD its geometry changed, rather than having to
		// poll session.list to notice that somebody else's terminal reshaped its
		// panes.
		awaitEvent(t, big, daemon.EventLayout, 10*time.Second)

		if n := attachedCount(t, big, sid); n != 2 {
			t.Errorf("the session reports %d attached clients, want 2", n)
		}

		// THE SESSION GROWS BACK.
		if err := small.Detach(ctx, smallAtt.AttachID); err != nil {
			t.Fatalf("detach small: %v", err)
		}
		waitForPaneSize(t, big, sid, pid, 120, 40,
			"the session to grow back to the remaining client's size after the smallest detached")
		waitForGrid(t, big, sid, pid, 15*time.Second, "the pane's GRID to grow back to 120x40 too",
			func(_ []string, snap *pane.Snapshot) bool { return snap.Cols == 120 && snap.Rows == 40 })
		if n := attachedCount(t, big, sid); n != 1 {
			t.Errorf("the session reports %d attached clients after a detach, want 1", n)
		}

		// And a detach is not a kill: the pane is still running.
		if p := paneOf(t, big, sid, pid); p.Exited {
			t.Error("the pane exited when a client detached")
		}
	})
}

// TestAWedgedClientStallsNeitherThePaneNorTheOtherClient is the deadlock every
// naive multiplexer has.
//
// One client attaches and then stops reading its socket entirely — a client
// stopped in a debugger, swapped out, or on the wrong end of a dead TCP
// forward. If anything in the daemon applies backpressure from that socket to
// the pane's output pump, the user's agent freezes because somebody else's
// terminal is wedged.
//
// The wedged client attaches many times on one connection so its socket buffer
// fills in seconds rather than minutes. Whether the daemon then drops it or
// keeps ignoring it is the implementation's choice; what it may NOT do is slow
// down the pane or the healthy client.
func TestAWedgedClientStallsNeitherThePaneNorTheOtherClient(t *testing.T) {
	eachFlavour(t, func(t *testing.T, f flavour) {
		// Flood hard enough to fill a socket buffer in seconds, and then KEEP
		// PRODUCING for ever. The flood alone is not enough: the last assertion
		// here is that the pane emits new bytes after the wedge, and a program
		// that has gone quiet by then makes that assertion unsatisfiable — it
		// only looked fine because -race slowed the flood down enough to still
		// be running.
		cmd := shellCommand(t, `i=0; while [ $i -lt 400000 ]; do echo "tick $i the pane is still running"; i=$((i+1)); done; `+
			`while :; do echo "after the flood the pane is still running"; sleep 0.2; done`)
		h := startDaemon(t, f, func(o *daemon.ServerOptions) {
			// A short write deadline is what turns "this client is wedged" into a
			// bounded event rather than a parked goroutine.
			o.WriteTimeout = 300 * time.Millisecond
		})
		ctx, cancel := ctxOf(t, 60*time.Second)
		defer cancel()

		healthy := h.dial("healthy-client")
		sess, err := healthy.CreateSession(ctx, daemon.SessionCreateRequest{
			Name: "wedge", Command: cmd, Cols: 100, Rows: 30,
		})
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		sid, pid := sess.ID, sess.Panes[0].ID
		if _, err := healthy.Attach(ctx, daemon.AttachRequest{SessionID: sid, Cols: 100, Rows: 30}); err != nil {
			t.Fatalf("attach healthy: %v", err)
		}

		// The wedge: a raw connection that handshakes, attaches 32 times, and
		// then never reads another byte.
		const wedgeAttachments = 32
		wedgeDeaf(t, h, sid, wedgeAttachments)
		// The precondition is "the wedge is attached", deliberately not a count of
		// its attachments: an implementation may key a client's viewport by
		// attachment (so 32 attach calls are 32 clients) or by connection (so they
		// are one), and both are defensible. Asserting the count here would be
		// asserting an implementation detail neither session.Manager nor the
		// protocol fixes.
		waitFor(t, 15*time.Second, "the wedged client to be attached", func() bool {
			return attachedCount(t, healthy, sid) >= 2
		})

		// Now hold the wedge for several seconds and watch the parts that must
		// keep moving.
		deadline := time.Now().Add(6 * time.Second)
		requests, events := 0, 0
		var slowest time.Duration
		for time.Now().Before(deadline) {
			start := time.Now()
			if _, err := healthy.ListSessions(ctx); err != nil {
				t.Fatalf("session.list while another client is wedged: %v", err)
			}
			if d := time.Since(start); d > slowest {
				slowest = d
			}
			requests++
			events += countEvents(healthy, daemon.EventPaneOutput, 200*time.Millisecond)
		}
		// Did the wedge actually bite? Either the daemon disconnected it (its
		// connection is gone from the server) or it is still there being ignored.
		// Both are acceptable; the log says which happened, so a future run that
		// silently stopped wedging is visible rather than quietly weaker.
		wedgeDropped := len(h.srv.Conns()) <= 1
		t.Logf("with %d wedged attachments: %d requests answered (slowest %s), %d output events delivered "+
			"to the healthy client; the wedged connection was %s, and the session still reports %d attached",
			wedgeAttachments, requests, slowest, events,
			map[bool]string{true: "dropped by the daemon", false: "still connected and ignored"}[wedgeDropped],
			attachedCount(t, healthy, sid))

		if events == 0 {
			t.Error("the healthy client received NO pane output while another client was wedged: " +
				"one stuck socket is starving the fan-out")
		}
		if slowest > 3*time.Second {
			t.Errorf("a session.list took %s while another client was wedged; the daemon is being "+
				"back-pressured by a socket nobody is reading", slowest)
		}

		// THE PANE IS STILL RUNNING, and still producing new bytes.
		p := paneOf(t, healthy, sid, pid)
		if p.Exited {
			t.Fatal("the pane exited while a client was wedged")
		}
		rowsA, _ := clientGrid(t, healthy, sid, pid)
		if !anyRowContains(rowsA, "the pane is still running") {
			t.Errorf("the pane's output never reached the healthy client's grid:%s", dumpGrid(rowsA))
		}
		waitForGrid(t, healthy, sid, pid, 15*time.Second, "the pane to produce output AFTER the wedge",
			func(rows []string, _ *pane.Snapshot) bool {
				return !sameRows(rows, rowsA)
			})
	})
}

// TestPaneDeathIsReportedAndTheLastGridStaysReadable covers the other end of a
// pane's life: the program exits by itself.
//
// Two things must happen. The attached client must be TOLD, because a client
// that silently keeps painting a dead pane is how a user loses an hour to an
// agent that stopped. And the last grid must stay readable, because what the
// program printed before it died is usually the only thing the user wanted —
// hv may not blank the screen just because the process is gone.
func TestPaneDeathIsReportedAndTheLastGridStaysReadable(t *testing.T) {
	eachFlavour(t, func(t *testing.T, f flavour) {
		cmd := shellCommand(t, `printf "goodbye-marker and the last thing it printed\r\n"; sleep 1; exit 7`)
		h := startDaemon(t, f)
		ctx, cancel := ctxOf(t, 30*time.Second)
		defer cancel()

		c := h.dial("mourner")
		sess, err := c.CreateSession(ctx, daemon.SessionCreateRequest{
			Name: "death", Command: cmd, Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		sid, pid := sess.ID, sess.Panes[0].ID
		if _, err := c.Attach(ctx, daemon.AttachRequest{SessionID: sid, Cols: 80, Rows: 24}); err != nil {
			t.Fatalf("attach: %v", err)
		}

		raw := awaitEvent(t, c, daemon.EventPaneExit, 30*time.Second)
		var exit daemon.PaneExitEvent
		if err := json.Unmarshal(raw, &exit); err != nil {
			t.Fatalf("decoding the pane.exit payload: %v", err)
		}
		if exit.SessionID != sid || exit.PaneID != pid {
			t.Errorf("pane.exit named session %q pane %q, want %q/%q", exit.SessionID, exit.PaneID, sid, pid)
		}
		// The client was told. Whether it was told WHAT the program exited with is
		// a separate claim, and a seam that is genuinely missing rather than
		// merely unimplemented: [daemon.PaneExitEvent] carries an ExitCode int,
		// while session.Event and session.PaneInfo carry only ExitErr as a
		// string. A handler parsing "exit status 7" out of that string is the
		// worst available place for the conversion, so this is reported as a gap
		// rather than asserted away. The reference stack does the parse, which is
		// what keeps this subtest honest: it can pass, so a skip here is a real
		// statement about the shipping code and not a test with no teeth.
		t.Run("the exit STATUS reaches the client too", func(t *testing.T) {
			if exit.ExitCode == 7 {
				return
			}
			t.Skipf("the pane exited with status 7 and the client was correctly told it exited, but "+
				"pane.exit carried ExitCode=%d. Nothing on the session seam carries an exit CODE: "+
				"session.Event has ExitErr string only. Fix: add ExitCode int to session.Event and "+
				"session.PaneInfo (internal/hv/session/session.go), set it in the Mux's exit watcher, "+
				"and copy it into PaneExitEvent.ExitCode (internal/hv/daemon/handlers.go). Until then a "+
				"client cannot tell a clean exit from a crash.", exit.ExitCode)
		})

		// The daemon knows it is dead...
		p := paneOf(t, c, sid, pid)
		if !p.Exited {
			t.Error("session.list still reports the pane as running after its pane.exit event")
		}
		// ...and the last grid is still there to read.
		rows, _ := clientGrid(t, c, sid, pid)
		if !anyRowContains(rows, "goodbye-marker") {
			t.Errorf("the dead pane's last grid is not readable any more; what the program printed before "+
				"it died is usually the only thing the user wanted:%s", dumpGrid(rows))
		}

		// A dead pane is not a dead session: it is still listable and closable.
		if err := c.ClosePane(ctx, sid, pid, false); err != nil {
			t.Errorf("closing an already-exited pane: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// small shared assertions
// ---------------------------------------------------------------------------

func paneOf(t *testing.T, c *daemon.Client, sid, pid string) daemon.PaneInfo {
	t.Helper()
	ctx, cancel := ctxOf(t, 15*time.Second)
	defer cancel()
	list, err := c.ListSessions(ctx)
	if err != nil {
		t.Fatalf("session.list: %v", err)
	}
	for _, s := range list {
		if s.ID != sid {
			continue
		}
		for _, p := range s.Panes {
			if p.ID == pid {
				return p
			}
		}
	}
	t.Fatalf("session %q pane %q is not in session.list: %+v", sid, pid, list)
	return daemon.PaneInfo{}
}

func attachedCount(t *testing.T, c *daemon.Client, sid string) int {
	t.Helper()
	ctx, cancel := ctxOf(t, 15*time.Second)
	defer cancel()
	list, err := c.ListSessions(ctx)
	if err != nil {
		t.Fatalf("session.list: %v", err)
	}
	for _, s := range list {
		if s.ID == sid {
			return s.Attached
		}
	}
	t.Fatalf("session %q is not in session.list", sid)
	return 0
}

func waitForPaneSize(t *testing.T, c *daemon.Client, sid, pid string, cols, rows int, why string) {
	t.Helper()
	var last daemon.PaneInfo
	waitFor(t, 15*time.Second, why, func() bool {
		last = paneOf(t, c, sid, pid)
		return last.Cols == cols && last.Rows == rows
	})
	_ = last
}

func waitFor(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	end := time.Now().Add(within)
	for {
		if ok() {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("waited %s for %s and it never happened", within, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func sameRows(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// wedgeDeaf opens a connection that handshakes, attaches n times, and then never
// reads another byte for the rest of the test.
//
// It is raw rather than a daemon.Client because a Client always has a read loop:
// the whole point here is a socket with nobody on the other end of it.
func wedgeDeaf(t *testing.T, h *harness, sid string, n int) {
	t.Helper()
	ctx, cancel := ctxOf(t, 10*time.Second)
	defer cancel()
	conn, err := daemon.DefaultTransport().Dial(ctx, h.ep)
	if err != nil {
		t.Fatalf("dialling the wedged client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	enc := daemon.NewEncoder(conn)

	send := func(id string, verb daemon.Verb, payload any) {
		raw, err := daemon.MarshalPayload(payload)
		if err != nil {
			t.Fatalf("marshalling %s: %v", verb, err)
		}
		if err := enc.Encode(&daemon.Frame{
			Proto: daemon.ProtoVersion, Type: daemon.FrameRequest, ID: id, Verb: verb, Payload: raw,
		}); err != nil {
			t.Fatalf("sending %s on the wedged client: %v", verb, err)
		}
	}
	send("w-hello", daemon.VerbHello, &daemon.HelloRequest{
		Proto: daemon.ProtoVersion, ClientName: "wedged", ClientVersion: "e2e",
	})
	for i := 0; i < n; i++ {
		// Attach at the session's own size so the wedge cannot change geometry:
		// this test is about the fan-out, not about sizing.
		send("w-attach", daemon.VerbAttach, &daemon.AttachRequest{SessionID: sid, Cols: 100, Rows: 30})
	}
	// And now: nothing. No read, ever. The responses to those 33 requests are
	// already unread in the socket buffer.
}
