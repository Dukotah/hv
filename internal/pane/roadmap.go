package pane

// Package-local notes for the pane seam ("Phase 2a/2b"; the phase names are
// explained in docs/ROADMAP.md). Kept in code, next to the thing they describe.
//
//  1. ONE REAL BACKEND. [PaneBackend] has exactly one real implementation, the
//     adapter over charmbracelet/x/vt in vt.go ([NewVT]). [Fake] is a test
//     double; nothing in hv constructs it in a production code path.
//
//  2. Deliberately unspecified, for a later lane to decide:
//     - [KeyEvent].Code's name set. 2d owns key naming because 2d owns the
//       keymap table; fixing the names here would have forced 2d to translate.
//     - Reflow on [PaneBackend.Resize]. 2b states and tests the policy; the
//       interface only promises the resize is not dropped.
//     - Scrollback selection. Phase 5. Search landed (#48) the way this note
//       asked: [Searcher] is a separate optional interface a backend may also
//       implement, not a method added to [PaneBackend] — libghostty has Search
//       and x/vt does not, and widening the required surface to the union of
//       both backends is how this seam would rot. Selection must follow suit.
//     - Kitty graphics. ADR-001 makes it a non-goal; there is no [Cell] field
//       for an image placement and adding one is a version bump, not a patch.
//
//  3. [Snapshot] carries a scrollback WINDOW, not the whole ring. Nobody has
//     yet picked the default window size; 2b should choose it where it reads the
//     ring, and the daemon's SnapshotFetchRequest.ScrollbackLines overrides it.
//
//  4. If x/vt's damage reporting turns out to be finer-grained than [Region]
//     can express usefully (its MoveDamage and ScrollDamage describe a copy, not
//     a repaint), the adapter must flatten them to repaint rectangles. That is
//     correct but wasteful on a scroll-heavy pane, and it is the first place to
//     look if reattach repaint is slow.
