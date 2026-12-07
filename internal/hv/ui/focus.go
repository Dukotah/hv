package ui

import "github.com/Dukotah/hv/internal/hv/rank"

// Focus is pinned to a session ID, never to a list index. Design brief item 2:
// the list re-polls every couple of seconds and rank order is significance order,
// so a row can move while the user's finger is on the way to enter. Pinning by ID
// means a reorder changes where the cursor is drawn, never what it points at.
//
// Everything in this file is pure so the reorder behaviour is table-testable
// without a terminal.

// indexOfID returns the position of id in items, or -1.
func indexOfID(items []rank.Item, id string) int {
	for i, it := range items {
		if it.Session.ID == id {
			return i
		}
	}
	return -1
}

// resolveFocus maps a pinned ID onto the current list. It returns the index to
// draw the cursor at and the ID that is actually focused now.
//
// If the pinned session is gone (finished, filtered out), focus falls to the row
// that now occupies the closest position we can justify: the first row. Falling to
// the top is deliberate — after the thing you were looking at disappears, the top
// of the Inbox is the most-significant remaining row, which is where attention
// should go anyway.
func resolveFocus(items []rank.Item, pinned string) (int, string) {
	if len(items) == 0 {
		return -1, ""
	}
	if i := indexOfID(items, pinned); i >= 0 {
		return i, pinned
	}
	return 0, items[0].Session.ID
}

// moveFocus returns the ID that focus should move to, delta rows from the pinned
// row. It clamps at both ends rather than wrapping: wrapping in a list whose top
// section is "waiting on you" would silently teleport the user from the urgent
// block to the quiet one.
func moveFocus(items []rank.Item, pinned string, delta int) string {
	idx, id := resolveFocus(items, pinned)
	if idx < 0 {
		return ""
	}
	next := idx + delta
	if next < 0 {
		next = 0
	}
	if next >= len(items) {
		next = len(items) - 1
	}
	if next == idx {
		return id
	}
	return items[next].Session.ID
}

// maxMarks is the number of numeric jump marks, bound to keys 1-9.
const maxMarks = 9

// jumpMarks binds marks 1..maxMarks to the current top rows, in displayed order.
// Index 0 of the returned slice is mark "1".
//
// Marks intentionally re-bind on every poll: they are "the top of what I am
// looking at right now", the two-keystroke path to the loudest rows, not stable
// handles. Stable per-session handles are Session.ID, which is what every action
// takes.
func jumpMarks(items []rank.Item) []string {
	n := len(items)
	if n > maxMarks {
		n = maxMarks
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, items[i].Session.ID)
	}
	return out
}

// markFor resolves a pressed digit (1-9) to a session ID. ok is false when the
// digit is out of range or nothing is bound to it.
func markFor(items []rank.Item, digit int) (string, bool) {
	if digit < 1 || digit > maxMarks {
		return "", false
	}
	marks := jumpMarks(items)
	if digit > len(marks) {
		return "", false
	}
	return marks[digit-1], true
}

// focusedItem returns the item focus currently points at.
func focusedItem(items []rank.Item, pinned string) (rank.Item, bool) {
	idx, _ := resolveFocus(items, pinned)
	if idx < 0 {
		return rank.Item{}, false
	}
	return items[idx], true
}
