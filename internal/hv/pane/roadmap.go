package pane

// Package-local debt notes for Phase 2a (the seam lane). Kept in code, next to
// the thing they describe, as internal/hv/fleet and internal/hv/ui do.
//
//  1. NO BACKEND SHIPS HERE. [PaneBackend] has exactly one real implementation
//     planned — Phase 2b's adapter over charmbracelet/x/vt — and it belongs in
//     2b's own file, not this package. [Fake] is a test double and the compiler
//     is the only thing that should ever construct it in production code paths
//     (it cannot: nothing in hv does).
//
//  2. Deliberately unspecified, for a later lane to decide:
//     - [KeyEvent].Code's name set. 2d owns key naming because 2d owns the
//       keymap table; fixing the names here would have forced 2d to translate.
//     - Reflow on [PaneBackend.Resize]. 2b states and tests the policy; the
//       interface only promises the resize is not dropped.
//     - Scrollback search and selection. Phase 5. If search lands, it is a new
//       optional interface a backend may also implement, not a method added to
//       [PaneBackend] — libghostty has Search and x/vt does not, and widening
//       the required surface to the union of both backends is how this seam
//       would rot.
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
