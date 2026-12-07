package input

// Package-local debt notes for Phase 2d (input). Kept in code, next to the
// thing they describe, as internal/hv/pane, internal/hv/fleet and
// internal/hv/ui do.
//
//  1. THE GATE LIVES HERE. [EncodePaste] and [Dispatcher.PasteText] are on the
//     paste path, so TestGateMultiLinePasteIsOneSequence,
//     TestGateOneWriteOneSequence, TestPasteCannotTerminateItself and
//     TestGateThroughTheDispatcher are not ordinary tests — docs/ROADMAP.md
//     makes multi-line paste a permanent gate, and ADR-001 says any backend
//     swap must re-pass it. Do not relax them to make a refactor compile.
//
//     What this package proves is the BYTES: one sequence, one write, one Paste
//     call, markers stripped, and — since
//     TestGateThroughTheRealEmulator — one bracketed sequence with three rows
//     intact on the wire out of a real pane.VT with DECSET 2004 set, not just
//     out of pane.Fake (which records verbatim and does not bracket, so the
//     fake can only ever prove the call count). What it still cannot prove is
//     that a real agent TUI then RENDERS one three-row prompt: that needs a
//     child process and the user's own ~/.claude, which this lane must not
//     touch. That half is spike/pty-render's and 2b's. The two halves together
//     are the gate; neither alone is.
//
//     The strip in [EncodePaste] runs to a fixpoint. It shipped as one pass,
//     which was an injection: deleting a marker joins its neighbours, and the
//     join can spell a marker the scan already passed
//     ("ESC[20"+ESC[200~+"1~" -> ESC[201~), so one pass ASSEMBLED the end
//     marker it was meant to remove. TestPasteStripCannotASSEMBLEAMarker is
//     the regression; do not "simplify" the loop back out.
//
//  2. [Keymap.Conflicts] only checks modes whose [Mode.PassesUnclaimed] is
//     true. That is deliberate (see its doc comment), but it means a future
//     mode that passes unclaimed keys — a "mouse-only" or "transparent
//     command" mode, say — is automatically in scope for shadow detection, and
//     a mode that swallows is automatically out. Think about which side a new
//     mode is on before adding it; the conflict test is only as strong as that
//     predicate.
//
//  3. [ClaudeCodeReserved] is hand-maintained against Claude Code's TUI. It
//     will go stale when the agent's own key table changes, and nothing here
//     can detect that. Two consequences: the list is per-agent and should grow
//     a second entry (Codex, Aider, Gemini CLI) when hv claims to support
//     them, and tuios.dev/harness already identifies WHICH agent a pane is
//     running, so the honest end state is reserved-keys-per-detected-agent
//     rather than one global list. Not built: it needs a keymap that can vary
//     per pane, which is a Phase 5b config question.
//
//  4. Deliberately NOT built here:
//     - Key repeat, key release events and the Kitty event-types flag. hv
//       advertises neither, and [EncodeKey] returns nil for a release.
//     - Mouse modes 1005 (UTF-8) and 1015 (urxvt). xterm's own documentation
//       says 1005 is ambiguous and 1015 collides; SGR 1006 is sufficient and
//       universal. [EncodeMouseX10] exists only to demonstrate the failure
//       past column 223.
//     - Focus-follows-click and drag-to-resize GESTURES. The roadmap lists
//       them under 2d, but which pane a click lands in and which split edge a
//       drag grabs are both pane-geometry questions, which is 2c's tree. This
//       package forwards mouse events; it does not own the layout. The seam is
//       [Dispatcher.Mouse], and the wiring note says so.
//     - A chord TREE (prefix, then a multi-key sequence). One prefix plus one
//       key covers hv's whole action set today, and a tree needs a timeout,
//       which needs a clock, which would make this package impure.
//
//  5. [MaxClipboardBytes] and [MaxPasteBytes] are policy numbers with no
//     config knob yet. They belong in config.toml, which ROADMAP 5b says must
//     land AFTER this lane precisely so that it can name what is configurable:
//     the prefix chord, per-mode bindings, the two caps, PasteOptions'
//     StripControls, and ClipboardOptions' AllowRead. [Keymap.Actions] exists
//     to give that schema its list of bindable action names.
//
//  6. [Dispatcher] is the only stateful type here and holds exactly one Mode.
//     If it ever grows a second field that two goroutines could touch, it needs
//     a mutex and a doc comment saying so — today it is explicitly not
//     goroutine-safe, because input for a pane arrives on one goroutine and
//     pretending otherwise would invite a second keyboard.
