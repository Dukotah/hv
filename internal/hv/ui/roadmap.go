package ui

// ROADMAP — internal/hv/ui, written at the end of Phase 1c.
//
// This file is documentation only; it compiles so it cannot rot unnoticed in a
// directory nobody opens. It covers the UI package alone. Fleet discovery,
// ranking policy and the action layer have their own roadmaps in their own
// packages; where this one depends on them, it says so.
//
// Guiding rule for everything below: the Console's job is to answer "who needs
// me?" in under a second. A feature that adds a glance's worth of reading cost
// has to buy it back twice over, or it does not land.
//
// ---------------------------------------------------------------------------
// Phase 1 debt — small, known, cheap. Clear before Phase 2 starts.
// ---------------------------------------------------------------------------
//
//  1a. DONE (Phase 1d review). The ID-wise fold was a copy of fleet.Merge living
//      in scan.go, and the copy had drifted: it overwrote a known Kind and
//      StartedAt from a later source, and it keyed only on ID, so a process scan
//      reporting "pid:1234" for a session the daemon calls "3a5c638e" appended a
//      duplicate row and could take Attachable away. scan.go now calls
//      fleet.Merge. If Options ever grows a Merger field, this is the one call
//      site to swap; the fold itself must stay in fleet.
//  1b. DONE (Phase 1d review). rank and actions landed, so the recover()s that
//      only hid "not written yet" are gone, along with the fallback bucketing
//      that was a second, undocumented copy of rank's ordering policy. What is
//      left is deliberate: the recover in scanOnce and in each runnerCmd/logsCmd
//      guards a tea.Cmd goroutine, where an escaping panic kills the program and
//      leaves the terminal in raw mode. Do not delete those; a panic there costs
//      the user their shell, not just a frame.
//  1c. DONE (Phase 1e polish). rowColumns() in view.go is the column model: name
//      flexes between a floor and a ceiling, meta is fixed because its content is,
//      why takes the slack, and columns are DROPPED rather than overflowed when
//      the width runs out. Below minWidth x minHeight the console renders
//      renderCramped instead of mush. TestRowColumnsStayInsideTheWidth and
//      TestEveryRenderedLineFitsTheWidth hold the budget at every width.
//  1d. PARTLY DONE (Phase 1d review). The poll now re-requests the focused row's
//      tail (model.syncLogs(force)), keeping the text already on screen until the
//      new tail arrives so the pane does not blink. Still open: the whole tail is
//      re-read and re-rendered every two seconds rather than diffed, so a long
//      log costs a full redraw per poll. FIX when it shows: ask the Runner for a
//      byte offset, or hash the tail and skip the redraw when it is unchanged.
//  1f. DONE (Phase 1e polish). Two bugs lived here. (a) Styled strings may not be
//      cut by rune count: the rule is still truncate the PLAIN text, THEN style
//      it, and TestRenderEmitsNoSlicedEscapes plus
//      TestDegradedRendersEmitOnlyWholeSGRSequences guard every mode, width and
//      degraded path. (b) Rune count is not display width: a 140-character
//      `claude --bg "<prompt>"` name, or any CJK name at two cells per rune,
//      overflowed its column and wrapped the row. width.go now measures and cuts
//      in CELLS via x/ansi (grapheme- and wide-aware), and every cut and pad in
//      the renderer goes through it.
//  1e. DONE (Phase 1e polish). The hierarchy is glyph-level as well as colour:
//      blocked rows carry a " ! " alarm cell, the blocked section header is a
//      full-width inverse band reading "▌ WAITING ON YOU (n)", and the status bar
//      carries an "n WAITING" badge; finished rows get "✓", working rows nothing.
//      lipgloss/v2 still does the colour degradation through bubbletea's
//      colorprofile writer — nothing here bypasses it. TestBlockedIsLoudWithoutColour
//      strips every escape from a frame and asserts the Inbox is still the loudest
//      thing in it.
//
//  1g. NEW (Phase 1e polish). Empty is four different states — never scanned,
//      genuinely idle fleet, every source errored, filter hides everything — and
//      each now gets its own sentence (model.emptyReason). If a fifth appears,
//      add it there, not to a generic "no sessions found".
//
// ---------------------------------------------------------------------------
// Phase 2 — panes. The Console stops being read-only.
// ---------------------------------------------------------------------------
//
//  2a. hv-owned sessions become one more fleet.Source, and the UI gains a second
//      class of row: sessions hv is the parent of. The visual language must make
//      ownership obvious, because the available actions differ (kill vs. "go ask
//      the terminal that owns it"). Proposal: a one-glyph ownership column, not a
//      second list — splitting the Inbox in two would break the single-glance
//      promise.
//  2b. Embedded panes replace the handoff for hv-owned sessions. tea.Exec stays
//      for everything else: handing the terminal over is the correct primitive for
//      a session another process owns, and it is why Phase 1 shipped with no
//      terminal emulation. Do not regress the attach path into an emulator.
//  2c. The modal layer the Phase 1 brief deliberately refused. Once panes exist
//      there is something to be modal about: a "pane mode" where keys go to the
//      pane and a prefix returns to the Console. Design it as ONE prefix key with
//      a visible mode indicator; the failure mode to avoid is a vim layer nobody
//      can remember.
//  2d. Layout engine: splits, zoom, and a saved layout per project cwd. This is
//      where lipgloss's Canvas/Compositor earns its keep; the current string-join
//      renderer will not carry it.
//
// ---------------------------------------------------------------------------
// Phase 2e — DONE in part. What the pane view does and does not do yet.
// ---------------------------------------------------------------------------
//
// Landed: panes.go (geometry to screen, damage-driven repaint, borders, the
// degraded screens), panekeys.go (key/mouse/paste routing through
// internal/hv/input), screen.go (the cell buffer and the SGR encoder). The
// Console gained ONE mode, modePanes; the Inbox is untouched and
// TestInboxStillBehavesWithAManagerAttached asserts the frame is byte-identical
// with and without a Manager attached.
//
// Roadmap items 2b and 2d are therefore done for hv-owned sessions: `enter` on
// one renders its panes in place, and `enter` on a session hv does not own is
// still the tea.Exec handoff Phase 1 shipped. 2c (the modal layer) did not land
// here because internal/hv/input already owns it: one prefix, ctrl+], with a
// visible mode indicator in the pane view's status bar.
//
// Open, in the order they will hurt:
//
//  2e-1. GEOMETRY IS NOT ON THE Manager INTERFACE. session.PaneInfo.Geometry is
//        a layout.Info, which is layout's structural view and carries no
//        rectangle, and Info.Panes lists only leaves — so the split nodes'
//        orientations and ratios are not reachable from a session.Info at all. A
//        renderer cannot place panes from that and must not invent the
//        arithmetic. The pane view therefore type-asserts one of two optional
//        interfaces (ui.PaneGeometry, ui.PaneLayout) and falls back to a
//        provisional tiling that is labelled as provisional in the status bar.
//        FIX: put a rectangle in PaneInfo, or Geometry on Manager, and delete
//        provisionalRects with the fallback branch of paneView.rects. This is
//        the one piece of this lane that is a contract gap rather than a
//        feature.
//  2e-2. REPAINT IS A TICK, NOT A WAKEUP. paneFPS polls every backend's Damage
//        33 times a second. It is cheap because the paint pass is damage-driven
//        — a quiet pane costs one Damage() call and zero cell writes — but it is
//        still a timer in a program that could be woken. The reason it is not
//        Subscribe: EventPaneOutput.Data is valid only while the receiver
//        handles it, so carrying it into a tea.Msg is a use-after-reuse, and
//        copying it buys nothing because the renderer paints from the grid.
//        FIX: subscribe, coalesce to a bare "something changed" signal, and send
//        THAT as the message; keep the tick as a floor so a dropped
//        subscription cannot freeze the screen.
//  2e-3. COPY MODE HAS NOTHING TO SCROLL. pane.PaneBackend exposes no scrollback
//        viewport, so prefix-[ and the copy-mode bindings report honestly that
//        scrollback is not wired. FIX needs a viewport offset on the backend
//        seam, which is a pane-package decision, not a ui one.
//  2e-4. CLIPBOARD PASTE IS NOT WIRED. Reading the system clipboard means an OSC
//        52 query and waiting for the terminal's reply; internal/hv/input has
//        the encoder, the Console has no reply plumbing. prefix-] says so rather
//        than silently doing nothing.
//  2e-5. Pane titles come from session.PaneInfo.Title, falling back to the
//        backend's Title() behind a guarded type assertion and then to the
//        command. If PaneInfo.Title is reliably populated, drop the assertion.
//  2e-6. paneView.zoomState INFERS zoom from "one visible slot out of more than
//        one pane", because session.Info carries no zoom flag. Add one and the
//        inference goes away.
//  2e-7. The pane view renders no scroll indicator, no pane numbers in the
//        borders beyond the title, and no divider drag. Mouse drag on a border
//        is the next cheap win: layout.ResizeSplit already exists and the hit
//        test already names the pane whose border was clicked.
//
// ---------------------------------------------------------------------------
// Phase 3 — the Console gets opinionated.
// ---------------------------------------------------------------------------
//
//  3a. Notifications. A session entering BucketBlocked while the user is in
//      another window is the event the whole tool exists to catch. Wire it to
//      Overseer's existing notifier rather than inventing a second one, and rate
//      limit per session ID so a flapping agent cannot spam.
//  3b. Bulk actions on a filtered set: filter to a project, then stop or respawn
//      everything that matched. Needs a confirmation step with the count spelled
//      out, and it needs the filter to be visible at the moment of confirming.
//  3c. Reply from the Console. Blocked sessions are usually blocked on one line of
//      input. Sending that line without attaching turns a 20-second context switch
//      into two keystrokes, and it is the highest-value feature on this list.
//      Gated on an actions.Runner method that can write to a background session's
//      stdin; design that contract in actions, not here.
//  3d. Sort/group toggles beyond g: by project, by harness, by age. Cheap, and it
//      is how a 30-session fleet stays readable.
//
// ---------------------------------------------------------------------------
// Phase 4 — lifecycle, shared with missionctl.
// ---------------------------------------------------------------------------
//
//  4a. Ack and snooze, hung off Session.ID exactly as missionctl.DeriveDecisions
//      does. An acked blocked session leaves the loud block without leaving the
//      list. This is the feature that keeps the Inbox honest once it is big enough
//      to ignore.
//  4b. Per-session history: how long it sat blocked, how often it needed input.
//      The report that justifies the tool to the person paying for the agents.
//  4c. Config file for keymap and palette. Last, not first: a keymap that is
//      configurable before it is right just ships the indecision to the user.
//
// ---------------------------------------------------------------------------
// Testing posture, which the roadmap must not erode.
// ---------------------------------------------------------------------------
//
// The split that makes this package testable without a TTY is: mapKey (keys to
// intents), focus.go (pinning, marks), fuzzy.go (matching) and scan.go (fold and
// degrade) are pure; model.go holds state and emits tea.Cmds; view.go only turns
// state into strings. Every feature above must land on one side of that line. If
// something needs a real terminal to test, it has been put in the wrong file.

// ---------------------------------------------------------------------------
// Debt found in the Phase 1 review, and how it was settled.
// ---------------------------------------------------------------------------
//
//   - Tmux targets were missing from the console. cmd/hv's own -once/-json path
//     annotated the merged fleet with fleet.Tmux; scanOnce did not, so
//     Session.TmuxTarget was always "" in the TUI, kindShort never said "tmux",
//     and the `enter`-jumps-to-a-pane branch of model.activate was unreachable
//     code while the text version reported the target. scanOnce now takes an
//     `annotator` and newModel supplies fleet.Tmux. Deliberately a field and not
//     an Options member: cmd/hv would only ever pass the one implementation, and
//     a parameter is what lets a test pass nil and shell out to nothing.
//     A tmux error is swallowed on purpose — tmux is optional, the fleet is whole
//     without it, and a 2-second poll would otherwise refill the status bar with
//     "tmux: executable file not found" and bury the errors that matter.
//   - Layout: a column of a lipgloss horizontal join is padded to the width of
//     its own widest line, not to the width it was budgeted. A list of short rows
//     left the frame narrower than the terminal and put the divider wherever the
//     longest reason string ended — then moved it on the next poll when that
//     string changed length. renderRow pads its body to the row budget and
//     renderList/renderPreview go through block() rather than lines(). If a new
//     column is added, it pads itself; the join will not do it.
//   - docs/HV.md's key table is a hand-mirror of keys.go's `bindings` and had
//     drifted on four rows. TestDocsKeyTableMatchesTheKeymap now fails on drift,
//     which is the only thing that keeps a prose mirror honest.
