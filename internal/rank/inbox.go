package rank

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
)

// bucketOrder is the significance order. Index is the sort key; it is the whole
// opinion of this package, so it lives in exactly one place.
var bucketOrder = map[Bucket]int{
	BucketBlocked: 0,
	BucketDone:    1,
	BucketWorking: 2,
	BucketUnknown: 3,
	BucketAside:   4,
}

// BucketFor maps a state onto its Inbox bucket. Anything unrecognised is Unknown
// rather than silently Working: a state we cannot read must not look calm.
func BucketFor(s fleet.State) Bucket {
	switch s {
	case fleet.StateNeedsInput, fleet.StateLimitReached:
		return BucketBlocked
	case fleet.StateIdle, fleet.StateDone:
		return BucketDone
	case fleet.StateWorking:
		return BucketWorking
	default:
		return BucketUnknown
	}
}

// stamp is the timestamp this session's age is measured from: when it last changed
// state, falling back to when it started.
func stamp(s fleet.Session) time.Time {
	if !s.LastChange.IsZero() {
		return s.LastChange
	}
	return s.StartedAt
}

// elapsed is now-since-t, clamped at zero. A source clock ahead of ours must not
// produce negative ages that invert the ordering.
func elapsed(t, now time.Time) time.Duration {
	if t.IsZero() {
		return 0
	}
	d := now.Sub(t)
	if d < 0 {
		return 0
	}
	return d
}

// why is the one-line explanation. Source wording wins; we only synthesise when
// the source had nothing to say. Never empty.
// whyMaxLen is the longest StateReason that may be used verbatim as Item.Why.
//
// fleet and rank both have a binding contract here and they pull in opposite
// directions: fleet requires StateReason to carry the full provenance of a state
// ("never drop it: a wrong state must be traceable to one rule"), while rank
// requires Why to be "one short line for the UI". Both are right. A source that
// explains itself in a sentence — ClaudeSource's is ~140 characters — is doing its
// job, but that sentence cannot be a list row.
//
// So: a short reason is shown verbatim, a long one is replaced by the synthesised
// label and left intact on Session.StateReason for a detail view to show. Nothing
// is lost, and the list stays readable.
const whyMaxLen = 60

func why(s fleet.Session, age time.Duration, now time.Time) string {
	// Trimmed, because a source that returns only whitespace has said nothing;
	// "never empty" has to mean never blank on screen, not merely len > 0.
	if r := strings.TrimSpace(s.StateReason); r != "" && len(r) <= whyMaxLen {
		return r
	}
	if s.LastChange.IsZero() || s.ChangeAtLeast {
		return undated(s, now)
	}
	switch s.State {
	case fleet.StateNeedsInput:
		return "waiting " + humanDur(age) + " for input"
	case fleet.StateLimitReached:
		return "rate limited " + humanDur(age) + " ago"
	case fleet.StateWorking:
		return "working " + humanDur(age)
	case fleet.StateIdle:
		return "idle " + humanDur(age)
	case fleet.StateDone:
		return "finished " + humanDur(age) + " ago"
	}
	return "state unknown"
}

// undated is the label for a session whose state began at a time nobody saw. A
// duration there would be a guess dressed as a fact: counted from the first
// scan it called a job that ended days ago "finished 2s ago", and counted from
// the session's start it called one that began a turn a moment ago "working
// 47h". So it names the state, and the one time that is known, as what it is.
func undated(s fleet.Session, now time.Time) string {
	var label string
	switch s.State {
	case fleet.StateNeedsInput:
		label = "waiting for input"
	case fleet.StateLimitReached:
		label = "rate limited"
	case fleet.StateWorking:
		label = "working"
	case fleet.StateIdle:
		label = "idle"
	case fleet.StateDone:
		label = "finished"
	default:
		return "state unknown"
	}
	if s.StartedAt.IsZero() {
		return label
	}
	return label + " · started " + humanDur(elapsed(s.StartedAt, now)) + " ago"
}

// humanDur renders a duration as a short, stable label: 45s, 12m, 3h, 3h20m.
func humanDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	default:
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
}

// unknownFinish is the Done score for a session whose finish time we do not know.
// It must sort behind every known finish: "most recently finished first" cannot
// promote a session that never told us when it finished, which a plain age of
// zero would do.
const unknownFinish = math.MinInt32

// scoreFor is the within-bucket sort key: higher first. The three rules the
// contract names are exactly the three branches here, and they live in one place
// so a bucket cannot quietly acquire a second ordering.
func scoreFor(b Bucket, st time.Time, age time.Duration) int {
	secs := int(age / time.Second)
	switch b {
	case BucketBlocked, BucketWorking:
		// Longest first.
		return secs
	case BucketDone:
		if st.IsZero() {
			return unknownFinish
		}
		// Most recently finished first, so a smaller age must score higher.
		return -secs
	default:
		// Unknown has no meaningful age; ID alone orders it, deterministically.
		return 0
	}
}
