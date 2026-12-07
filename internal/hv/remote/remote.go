// Package remote is hv's client-side session.Manager: the half that makes the
// daemon worth running.
//
// Phase 2e gave the daemon panes and proved they survive a client dropping dead.
// What it did not give anyone was a way to SEE a daemon-owned pane from another
// process — the Console renders through session.Manager.Backend, which only an
// in-process Manager can answer. So hv could own panes that outlive a terminal,
// and could not show them to a second terminal. This package closes that.
//
// # The design, in one paragraph
//
// A remote client keeps its OWN VT emulator per pane, seeded from
// snapshot.fetch and fed the pane's output bytes from EventPaneOutput.Data.
// Backend returns that local mirror, so internal/hv/ui paints a remote pane with
// exactly the code that paints a local one — one renderer, not two. Writes,
// resizes, splits and kills are protocol calls. Geometry comes from
// SessionInfo.Layout (daemon.SessionLayout.Nodes), matched to panes by ID, so a
// remote console tiles with the same layout.Info the daemon's layout tree
// produced rather than a second, drifting guess.
//
// # The rules a mirror has to obey
//
//  1. A GAP IS A REPAINT, NEVER A HOLE. PaneOutputEvent.Seq increases per pane.
//     A gap, or an EventResync, means the mirror is stale: re-fetch the
//     snapshot and Restore it. Painting on regardless is how a client shows a
//     grid that never existed.
//  2. A DEAD DAEMON IS NOT A DEAD PANE. Losing the connection must leave the
//     Manager answering with the last known state and a clear error on calls —
//     never panic, never report panes as exited. The panes are fine; this
//     process just cannot see them.
//  3. NOTHING HERE OWNS A PROCESS. Close detaches and drops mirrors. It must
//     never kill a session, exactly as session.Mux.Close does not.
//  4. KEYSTROKES KEEP THEIR SANITISER. Write carries raw bytes only. Anything
//     that means a key, a mouse report or a paste goes through
//     internal/hv/input and pane_write's bracketed flag, so the ESC[201~
//     injection sanitizePaste exists to stop cannot be re-opened by routing a
//     paste through the wire.
package remote

// The contract for this package, asserted in code once Manager exists:
//
//	var _ session.Manager = (*Manager)(nil)
//
// Everything internal/hv/ui and cmd/hv need from a remote daemon is already
// named by session.Manager. No new interface is introduced for "the remote
// case": one renderer, one Manager contract, two implementations.
