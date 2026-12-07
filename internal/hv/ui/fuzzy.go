package ui

import (
	"strings"
	"unicode"

	"github.com/Dukotah/hv/internal/hv/rank"
)

// fuzzyMatch reports whether pattern occurs in target as a case-insensitive
// subsequence, plus a score where higher is a better match.
//
// Deliberately hand-rolled: the brief forbids new dependencies, and tuxmux-style
// entry only needs subsequence matching. The scoring exists so that typing "crm"
// puts ~/work/crm above ~/c/other/random/m, which is the whole point of a filter
// you drive blind.
//
// Scoring rules (greedy left-to-right, so it is total and deterministic):
//   - +16 per matched rune.
//   - +12 extra when the match is adjacent to the previous match (contiguous runs
//     beat scattered ones).
//   - +10 extra when the match sits on a word boundary (string start, or after a
//     separator such as /, -, _, ., space, or at a lower→upper camel hump).
//   - -1 per rune skipped before the first match, capped at -20, so earlier
//     matches win among otherwise equal candidates.
//
// An empty pattern matches everything with score 0.
func fuzzyMatch(pattern, target string) (int, bool) {
	if pattern == "" {
		return 0, true
	}
	pat := []rune(strings.ToLower(pattern))
	tgt := []rune(target)
	low := []rune(strings.ToLower(target))

	score := 0
	pi := 0
	prevMatch := -2
	firstMatch := -1

	for ti := 0; ti < len(low) && pi < len(pat); ti++ {
		if low[ti] != pat[pi] {
			continue
		}
		if firstMatch < 0 {
			firstMatch = ti
		}
		score += 16
		if ti == prevMatch+1 {
			score += 12
		}
		if isBoundary(tgt, ti) {
			score += 10
		}
		prevMatch = ti
		pi++
	}
	if pi < len(pat) {
		return 0, false
	}
	if firstMatch > 0 {
		penalty := firstMatch
		if penalty > 20 {
			penalty = 20
		}
		score -= penalty
	}
	return score, true
}

// isBoundary reports whether index i in runes starts a "word" for matching
// purposes.
func isBoundary(runes []rune, i int) bool {
	if i == 0 {
		return true
	}
	prev := runes[i-1]
	switch prev {
	case '/', '\\', '-', '_', '.', ' ', ':', '@':
		return true
	}
	return unicode.IsLower(prev) && unicode.IsUpper(runes[i])
}

// filterTargets is the haystack one row offers the filter: name then cwd, in that
// order, so a name hit outranks a path hit.
func filterTargets(it rank.Item) []string {
	return []string{it.Session.Name, it.Session.CWD}
}

// matchItem scores a row against the query. The best-scoring field wins, with a
// field-order penalty so a name match beats an equal-scoring cwd match.
func matchItem(it rank.Item, query string) (int, bool) {
	if query == "" {
		return 0, true
	}
	best := 0
	found := false
	for i, field := range filterTargets(it) {
		if field == "" {
			continue
		}
		s, ok := fuzzyMatch(query, field)
		if !ok {
			continue
		}
		s -= i * 4
		if !found || s > best {
			best, found = s, true
		}
	}
	return best, found
}

// filterItems keeps only rows matching query. Order is preserved from the ranked
// input: rank order is the product opinion and the filter must not reshuffle it,
// only subtract. (Score is used to break nothing today; it is kept so a future
// "sort by match" toggle has the data.)
func filterItems(items []rank.Item, query string) []rank.Item {
	if strings.TrimSpace(query) == "" {
		return items
	}
	out := make([]rank.Item, 0, len(items))
	for _, it := range items {
		if _, ok := matchItem(it, query); ok {
			out = append(out, it)
		}
	}
	return out
}
