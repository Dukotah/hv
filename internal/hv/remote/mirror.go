package remote

// mirror.go is the part of this package that is easy to get wrong, so the
// ordering discipline is stated here once, in full, and tested in
// mirror_test.go.
//
// # What a mirror is
//
// One local [pane.VT] per remote pane, seeded from snapshot.fetch and fed the
// pane's output bytes from EventPaneOutput.Data. The daemon's grid is the
// authority; this is a copy that must never show a grid that never existed.
//
// # The ordering discipline
//
// Two hazards, pulling in opposite directions:
//
//   - A snapshot can arrive AFTER output bytes that the daemon produced after
//     taking it. Restoring and throwing those bytes away leaves a hole that
//     never heals.
//   - Bytes that the snapshot ALREADY CONTAINS can arrive after it, because a
//     response and an event frame are written by different goroutines on the
//     daemon side and nothing orders them. Applying those on top of the restored
//     grid prints the same text twice.
//
// Terminal bytes are not idempotent, so there is no "apply twice safely". The
// discipline is therefore: AROUND A RESYNC, NO BYTE IS EVER APPLIED. A pane in
// resync buffers nothing and paints nothing from the stream; it is brought back
// by authoritative snapshots alone, and it leaves resync only at a moment when
// the stream is demonstrably quiet:
//
//  1. A gap in Seq, an EventResync, or the client's own event buffer
//     overflowing marks the pane stale. From then on arriving output is
//     DISCARDED (not queued), and the fact that it arrived is recorded as
//     `dirty`.
//  2. The resync loop clears dirty, waits ResyncSettle, and checks it again.
//     Quiet means nothing is in flight; still dirty means the pane is talking,
//     so it waits again, up to ResyncMaxWait.
//  3. It then fetches a snapshot and Restores it. If the window from "dirty
//     cleared" to "Restore done" stayed quiet, every byte the daemon had
//     produced is in that snapshot and the next byte to arrive is strictly
//     after it: the pane leaves resync, and the next output event re-anchors
//     the sequence. Otherwise the pane STAYS in resync and another cycle runs,
//     so a flooded pane is mirrored by periodic snapshots rather than frozen.
//  4. An event whose Seq is at or below the highest Seq already seen is a chunk
//     from before the resync, is already in the snapshot that ended it, and is
//     dropped rather than painted.
//
// The residual window is honest and bounded: a chunk that was already in the
// snapshot, and that the daemon's attachment writer delayed past a full quiet
// window AND the fetch round trip, would be applied once on top of it. The wire
// carries no "the snapshot covers Seq N" watermark, so this cannot be closed
// from the client alone; adding one to SnapshotFetchResponse is the fix, and it
// has to be computed inside the daemon's attachment reader, which is the only
// place that sits between two output events. Until then the failure mode is one
// duplicated chunk of text that the program's next repaint corrects — chosen
// over a permanent hole, which nothing corrects.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/pane"
	"github.com/Dukotah/hv/internal/hv/session"
)

// mirror is one pane's local emulator and its resync state machine.
type mirror struct {
	m    *Manager
	sess session.ID
	pane session.PaneID
	vt   *pane.VT
	// be is what the UI is handed: vt for painting, the daemon for input.
	be *inputForwarder

	mu sync.Mutex
	// nextSeq is the Seq the next output event must carry to be applied.
	nextSeq uint64
	// highSeq is the highest Seq ever seen for this pane. A chunk at or below it
	// after a resync has already been painted by the snapshot.
	highSeq  uint64
	anchored bool
	stale    bool
	dirty    bool
	closed   bool

	wake      chan struct{}
	stop      chan struct{}
	stopOnce  sync.Once
	loopDone  chan struct{}
	drainDone chan struct{}
}

// newMirrorLocked builds a mirror. It is called with the Manager's mutex held
// and starts no network traffic of its own: seeding is the caller's to do, with
// a context it owns.
func (m *Manager) newMirrorLocked(id session.ID, p session.PaneID, cols, rows int) *mirror {
	if cols < 1 {
		cols = session.DefaultCols
	}
	if rows < 1 {
		rows = session.DefaultRows
	}
	mi := &mirror{
		m:         m,
		sess:      id,
		pane:      p,
		vt:        pane.NewVT(cols, rows, m.opt.ScrollbackLines),
		stale:     true,
		wake:      make(chan struct{}, 1),
		stop:      make(chan struct{}),
		loopDone:  make(chan struct{}),
		drainDone: make(chan struct{}),
	}
	mi.be = newInputForwarder(mi)
	m.mirrors[paneKey{id, p}] = mi
	go mi.loop()
	go mi.drainInput()
	return mi
}

// drainInput throws away everything the mirror's emulator wants to send to a
// PTY, forever.
//
// This is not tidiness, it is a deadlock fix. x/vt answers device reports (DA,
// DSR, OSC colour queries) by WRITING INTO its input pipe, which is unbuffered:
// a program whose output contains a cursor-position query would block
// [pane.VT.Write] — and with it this client's whole event pump — until somebody
// read it. A mirror also must not answer those reports even if it could: the
// real pane already did, and a second answer would be typed into the agent.
func (mi *mirror) drainInput() {
	defer close(mi.drainDone)
	_, _ = io.Copy(io.Discard, mi.vt.Input())
}

func (mi *mirror) nudge() {
	select {
	case mi.wake <- struct{}{}:
	default:
	}
}

// markStale puts the pane into resync and tells the Manager's subscribers to
// expect a repaint. reason is for the log only.
func (mi *mirror) markStale(reason string) {
	mi.mu.Lock()
	if mi.closed {
		mi.mu.Unlock()
		return
	}
	already := mi.stale
	mi.stale = true
	mi.dirty = true
	mi.mu.Unlock()
	mi.nudge()
	if !already {
		mi.m.log.Debug("pane mirror is stale", "session", mi.sess, "pane", mi.pane, "why", reason)
		mi.m.emit(session.Event{Kind: session.EventResync, Session: mi.sess, Pane: mi.pane})
	}
}

// apply feeds one output event to the mirror. It is called from the event pump
// and must not block on anything slow.
func (mi *mirror) apply(ev *daemon.PaneOutputEvent) {
	mi.mu.Lock()
	if mi.closed {
		mi.mu.Unlock()
		return
	}
	prevHigh := mi.highSeq
	if ev.Seq > mi.highSeq {
		mi.highSeq = ev.Seq
	}

	switch {
	case mi.stale:
		// In resync nothing from the stream is painted, and the arrival is
		// recorded so the loop knows the pane is not quiet yet.
		mi.dirty = true
		mi.mu.Unlock()
		mi.nudge()
		return

	case !mi.anchored:
		if ev.Seq != 0 && ev.Seq <= prevHigh {
			// A chunk from before the resync that just ended: the snapshot that
			// ended it already contains these bytes.
			mi.mu.Unlock()
			return
		}
		mi.anchored = true
		mi.nextSeq = ev.Seq + 1

	case ev.Seq == mi.nextSeq:
		mi.nextSeq++

	case ev.Seq < mi.nextSeq:
		// Already applied. Frames on one connection do not reorder, so this is
		// a straggler from before a resync, not a protocol surprise.
		mi.mu.Unlock()
		return

	default:
		// A GAP IS A REPAINT, NEVER A HOLE.
		reason := fmt.Sprintf("seq gap: expected %d, got %d", mi.nextSeq, ev.Seq)
		mi.mu.Unlock()
		mi.markStale(reason)
		return
	}

	_, err := mi.vt.Write(ev.Data)
	mi.mu.Unlock()
	if err != nil && !errors.Is(err, pane.ErrClosed) {
		mi.m.log.Debug("writing to a pane mirror failed", "session", mi.sess, "pane", mi.pane, "err", err)
	}
}

// seed does the first fetch inline, so a Backend handed to a renderer is
// already paintable. It shares the resolve rule with the resync loop.
func (mi *mirror) seed(ctx context.Context) error {
	mi.mu.Lock()
	mi.dirty = false
	mi.mu.Unlock()
	snap, err := mi.fetch(ctx)
	if err != nil {
		mi.nudge()
		return err
	}
	if !mi.applySnapshot(snap, true) {
		mi.nudge()
	}
	return nil
}

// fetch asks the daemon for the pane's authoritative grid. No lock is held: it
// is a socket round trip.
func (mi *mirror) fetch(ctx context.Context) (*pane.Snapshot, error) {
	res, err := mi.m.c.FetchSnapshot(ctx, daemon.SnapshotFetchRequest{
		SessionID:       string(mi.sess),
		PaneID:          string(mi.pane),
		ScrollbackLines: mi.m.opt.ScrollbackLines,
	})
	if err != nil {
		return nil, mi.m.callErr(err, mi.sess, mi.pane)
	}
	if len(res.Encoded) == 0 {
		return nil, fmt.Errorf("remote: empty snapshot for pane %s", mi.pane)
	}
	snap, err := pane.DecodeSnapshot(res.Encoded)
	if err != nil {
		// A snapshot this build cannot decode is not fatal: the pane stays in
		// resync and is re-fetched, exactly as SnapshotFetchResponse documents.
		return nil, fmt.Errorf("remote: decode snapshot for pane %s: %w", mi.pane, err)
	}
	return snap, nil
}

// applySnapshot restores the grid and reports whether the pane left resync.
//
// quiet says the caller observed no output between clearing dirty and now. Only
// a quiet window may end a resync; see the discipline at the top of this file.
func (mi *mirror) applySnapshot(snap *pane.Snapshot, quiet bool) (resolved bool) {
	mi.mu.Lock()
	if mi.closed {
		mi.mu.Unlock()
		return true
	}
	if err := mi.vt.Restore(snap); err != nil {
		mi.mu.Unlock()
		mi.m.log.Debug("restoring a pane mirror failed", "session", mi.sess, "pane", mi.pane, "err", err)
		return false
	}
	if quiet && !mi.dirty {
		mi.stale = false
		// Unanchored: the next event defines the sequence, because the snapshot
		// carries no Seq of its own.
		mi.anchored = false
		mi.nextSeq = 0
		resolved = true
	}
	mi.mu.Unlock()

	// The grid changed under the renderer's feet. EventPaneOutput with no Data
	// is this package's "read the mirror again": an in-process renderer paints
	// from Backend and ignores Data anyway, and EventResync would say "you lost
	// output", which is no longer true once the authoritative grid is in.
	mi.m.emit(session.Event{Kind: session.EventPaneOutput, Session: mi.sess, Pane: mi.pane})
	return resolved
}

// loop runs one resync cycle per wake-up.
func (mi *mirror) loop() {
	defer close(mi.loopDone)
	for {
		select {
		case <-mi.stop:
			return
		case <-mi.wake:
		}
		mi.resyncOnce()
	}
}

func (mi *mirror) resyncOnce() {
	settle := mi.m.opt.ResyncSettle
	deadline := time.Now().Add(mi.m.opt.ResyncMaxWait)

	quiet := false
	for {
		mi.mu.Lock()
		closed, stale := mi.closed, mi.stale
		mi.dirty = false
		mi.mu.Unlock()
		if closed || !stale {
			return
		}
		t := time.NewTimer(settle)
		select {
		case <-mi.stop:
			t.Stop()
			return
		case <-t.C:
		}
		mi.mu.Lock()
		dirty := mi.dirty
		mi.mu.Unlock()
		if !dirty {
			quiet = true
			break
		}
		if !time.Now().Before(deadline) {
			// Still talking. Refresh anyway and stay in resync: a mirror that
			// waits for silence is blank for as long as the agent is busy,
			// which is when the user is watching.
			break
		}
	}

	// The fetch is bounded by FetchTimeout AND by mi.stop: close waits for this
	// loop, and a Manager whose Close blocked for a whole fetch timeout because
	// one pane happened to be resyncing would look like a hung terminal.
	ctx, cancel := context.WithTimeout(context.Background(), mi.m.opt.FetchTimeout)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-mi.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	snap, err := mi.fetch(ctx)
	cancel()
	<-watchDone
	if err != nil {
		if !mi.m.alive() {
			// A DEAD DAEMON IS NOT A DEAD PANE: stop trying, keep the stale
			// grid, report nothing as exited. Backend still hands it out.
			mi.m.log.Debug("giving up on resync: the connection is gone",
				"session", mi.sess, "pane", mi.pane)
			return
		}
		mi.m.log.Debug("snapshot fetch during resync failed", "session", mi.sess, "pane", mi.pane, "err", err)
		mi.nudge()
		return
	}
	// Let the pump catch up with everything that reached us before this
	// response did, and count any of it as noise: see settleEvents.
	mi.m.settleEvents(mi.stop)
	mi.mu.Lock()
	if mi.dirty {
		quiet = false
	}
	mi.mu.Unlock()
	if !mi.applySnapshot(snap, quiet) {
		mi.nudge()
	}
}

// close drops the mirror. It ends no process: a mirror is a copy of a grid, and
// the pane it copies belongs to the daemon.
func (mi *mirror) close() {
	mi.mu.Lock()
	if mi.closed {
		mi.mu.Unlock()
		return
	}
	mi.closed = true
	mi.mu.Unlock()
	mi.stopOnce.Do(func() { close(mi.stop) })
	mi.be.wait()
	// Closing the emulator makes Input return io.EOF, which is what ends
	// drainInput.
	_ = mi.vt.Close()
	<-mi.loopDone
	<-mi.drainDone
}

func (m *Manager) dropMirror(id session.ID, p session.PaneID) {
	m.mu.Lock()
	mi := m.mirrors[paneKey{id, p}]
	delete(m.mirrors, paneKey{id, p})
	m.mu.Unlock()
	if mi != nil {
		mi.close()
	}
}

// mirrorFor returns an existing mirror without creating one. The pump uses it:
// an output event for a pane nothing is rendering must not conjure an emulator
// and a snapshot fetch per pane the user never looked at.
func (m *Manager) mirrorFor(id session.ID, p session.PaneID) *mirror {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mirrors[paneKey{id, p}]
}

// staleAll marks every mirror stale. It is the answer to a gap nobody can
// attribute to one pane — the client's own event buffer overflowing — where
// every pane is suspect.
func (m *Manager) staleAll(id session.ID, reason string) {
	m.mu.Lock()
	var all []*mirror
	for k, mi := range m.mirrors {
		if id == "" || k.s == id {
			all = append(all, mi)
		}
	}
	m.mu.Unlock()
	for _, mi := range all {
		mi.markStale(reason)
	}
}
