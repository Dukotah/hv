package rank

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/fleet"
)

// base is the fixed clock every test measures from. Never time.Now().
var base = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// sess builds a session whose state last changed `ago` before base.
func sess(id string, st fleet.State, ago time.Duration) fleet.Session {
	return fleet.Session{
		ID:         id,
		State:      st,
		StartedAt:  base.Add(-ago - time.Hour),
		LastChange: base.Add(-ago),
	}
}

func ids(items []Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Session.ID
	}
	return out
}

func TestBucketFor(t *testing.T) {
	tests := []struct {
		state fleet.State
		want  Bucket
	}{
		{fleet.StateNeedsInput, BucketBlocked},
		{fleet.StateLimitReached, BucketBlocked},
		{fleet.StateIdle, BucketDone},
		{fleet.StateDone, BucketDone},
		{fleet.StateWorking, BucketWorking},
		{fleet.StateUnknown, BucketUnknown},
		{fleet.State(""), BucketUnknown},
		{fleet.State("garbage-from-a-future-harness"), BucketUnknown},
	}
	for _, tc := range tests {
		t.Run(string(tc.state), func(t *testing.T) {
			if got := BucketFor(tc.state); got != tc.want {
				t.Fatalf("BucketFor(%q) = %q, want %q", tc.state, got, tc.want)
			}
		})
	}
}

func TestInboxOrdering(t *testing.T) {
	tests := []struct {
		name string
		in   []fleet.Session
		want []string
	}{
		{
			name: "empty",
			in:   nil,
			want: nil,
		},
		{
			name: "bucket precedence beats every within-bucket signal",
			in: []fleet.Session{
				sess("unk", fleet.StateUnknown, time.Minute),
				sess("work", fleet.StateWorking, 9*time.Hour),
				sess("done", fleet.StateDone, time.Second),
				sess("block", fleet.StateNeedsInput, time.Second),
			},
			want: []string{"block", "done", "work", "unk"},
		},
		{
			name: "a nine-hour worker loses to a one-second block",
			in: []fleet.Session{
				sess("marathon", fleet.StateWorking, 9*time.Hour),
				sess("just-blocked", fleet.StateNeedsInput, time.Second),
			},
			want: []string{"just-blocked", "marathon"},
		},
		{
			name: "blocked: longest waiting first, both blocked states mixed",
			in: []fleet.Session{
				sess("b-short", fleet.StateNeedsInput, 30*time.Second),
				sess("b-longest", fleet.StateLimitReached, 4*time.Hour),
				sess("b-mid", fleet.StateNeedsInput, 20*time.Minute),
			},
			want: []string{"b-longest", "b-mid", "b-short"},
		},
		{
			name: "done: most recently finished first, idle and done mixed",
			in: []fleet.Session{
				sess("d-old", fleet.StateIdle, 3*time.Hour),
				sess("d-fresh", fleet.StateDone, 5*time.Second),
				sess("d-mid", fleet.StateDone, 10*time.Minute),
			},
			want: []string{"d-fresh", "d-mid", "d-old"},
		},
		{
			name: "working: longest running first",
			in: []fleet.Session{
				sess("w-new", fleet.StateWorking, time.Second),
				sess("w-old", fleet.StateWorking, 2*time.Hour),
				sess("w-mid", fleet.StateWorking, 7*time.Minute),
			},
			want: []string{"w-old", "w-mid", "w-new"},
		},
		{
			name: "ties break on ID inside every bucket",
			in: []fleet.Session{
				sess("c", fleet.StateNeedsInput, time.Minute),
				sess("a", fleet.StateNeedsInput, time.Minute),
				sess("b", fleet.StateNeedsInput, time.Minute),
			},
			want: []string{"a", "b", "c"},
		},
		{
			name: "future timestamps clamp to zero age rather than inverting order",
			in: []fleet.Session{
				sess("ahead", fleet.StateWorking, -5*time.Hour),
				sess("real", fleet.StateWorking, time.Minute),
			},
			want: []string{"real", "ahead"},
		},
		{
			name: "zero LastChange falls back to StartedAt",
			in: []fleet.Session{
				{ID: "started-long-ago", State: fleet.StateWorking, StartedAt: base.Add(-3 * time.Hour)},
				{ID: "started-recently", State: fleet.StateWorking, StartedAt: base.Add(-time.Minute)},
			},
			want: []string{"started-long-ago", "started-recently"},
		},
		{
			name: "no timestamps at all is age zero, still ordered by ID",
			in: []fleet.Session{
				{ID: "z", State: fleet.StateWorking},
				{ID: "a", State: fleet.StateWorking},
			},
			want: []string{"a", "z"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ids(Inbox(tc.in, base))
			if len(tc.want) == 0 {
				if len(got) != 0 {
					t.Fatalf("want empty, got %v", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestInboxBucketsAreContiguousAndInOrder guards the section-header invariant: the
// UI prints headers as it walks the list, so a bucket may never reappear.
func TestInboxBucketsAreContiguousAndInOrder(t *testing.T) {
	var in []fleet.Session
	states := []fleet.State{
		fleet.StateWorking, fleet.StateDone, fleet.StateNeedsInput,
		fleet.StateUnknown, fleet.StateIdle, fleet.StateLimitReached,
	}
	for i, st := range states {
		for j := 0; j < 3; j++ {
			in = append(in, sess(fmt.Sprintf("s%02d-%d", i, j), st, time.Duration(j)*time.Minute))
		}
	}
	items := Inbox(in, base)
	last := -1
	for _, it := range items {
		o := bucketOrder[it.Bucket]
		if o < last {
			t.Fatalf("bucket %q (order %d) appeared after order %d", it.Bucket, o, last)
		}
		last = o
	}
}

// TestInboxDeterministicUnderShuffle is the anti-flicker test: the same fleet in any
// input order must rank identically, every run.
func TestInboxDeterministicUnderShuffle(t *testing.T) {
	in := []fleet.Session{
		sess("a1", fleet.StateNeedsInput, time.Minute),
		sess("a2", fleet.StateNeedsInput, time.Minute),
		sess("a3", fleet.StateLimitReached, time.Minute),
		sess("b1", fleet.StateDone, 2*time.Minute),
		sess("b2", fleet.StateIdle, 2*time.Minute),
		sess("c1", fleet.StateWorking, 3*time.Minute),
		sess("c2", fleet.StateWorking, 3*time.Minute),
		sess("d1", fleet.StateUnknown, 0),
		sess("d2", fleet.StateUnknown, 9*time.Hour),
	}
	want := ids(Inbox(in, base))

	rng := rand.New(rand.NewSource(1))
	for run := 0; run < 200; run++ {
		shuffled := make([]fleet.Session, len(in))
		copy(shuffled, in)
		rng.Shuffle(len(shuffled), func(i, j int) {
			shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
		})
		if got := ids(Inbox(shuffled, base)); !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d: order = %v, want %v", run, got, want)
		}
	}
}

func TestWhyNeverEmpty(t *testing.T) {
	states := []fleet.State{
		fleet.StateWorking, fleet.StateIdle, fleet.StateNeedsInput,
		fleet.StateLimitReached, fleet.StateDone, fleet.StateUnknown,
		fleet.State(""), fleet.State("weird"),
	}
	ages := []time.Duration{0, 5 * time.Second, 12 * time.Minute, 3 * time.Hour, 25*time.Hour + 3*time.Minute}
	for _, st := range states {
		for _, age := range ages {
			t.Run(fmt.Sprintf("%s/%s", st, age), func(t *testing.T) {
				items := Inbox([]fleet.Session{sess("x", st, age)}, base)
				if len(items) != 1 {
					t.Fatalf("want 1 item, got %d", len(items))
				}
				if strings.TrimSpace(items[0].Why) == "" {
					t.Fatalf("Why empty for state %q age %v", st, age)
				}
			})
		}
	}
}

func TestWhyPrefersStateReason(t *testing.T) {
	s := sess("x", fleet.StateNeedsInput, 4*time.Minute)
	s.StateReason = "rule prompt-pending: no spinner, trailing '?'"
	items := Inbox([]fleet.Session{s}, base)
	if items[0].Why != s.StateReason {
		t.Fatalf("Why = %q, want the source's StateReason %q", items[0].Why, s.StateReason)
	}
}

func TestWhySynthesised(t *testing.T) {
	tests := []struct {
		state fleet.State
		age   time.Duration
		want  string
	}{
		{fleet.StateWorking, 12 * time.Minute, "working 12m"},
		{fleet.StateNeedsInput, 4 * time.Minute, "waiting 4m for input"},
		{fleet.StateLimitReached, 90 * time.Minute, "rate limited 1h30m ago"},
		{fleet.StateIdle, 45 * time.Second, "idle 45s"},
		{fleet.StateDone, 2 * time.Hour, "finished 2h ago"},
		{fleet.StateUnknown, time.Hour, "state unknown"},
	}
	for _, tc := range tests {
		t.Run(string(tc.state), func(t *testing.T) {
			items := Inbox([]fleet.Session{sess("x", tc.state, tc.age)}, base)
			if items[0].Why != tc.want {
				t.Fatalf("Why = %q, want %q", items[0].Why, tc.want)
			}
		})
	}
}

func TestHumanDur(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0s"},
		{0, "0s"},
		{999 * time.Millisecond, "0s"},
		{59 * time.Second, "59s"},
		{time.Minute, "1m"},
		{59*time.Minute + 59*time.Second, "59m"},
		{time.Hour, "1h"},
		{3*time.Hour + 20*time.Minute, "3h20m"},
		{25 * time.Hour, "25h"},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			if got := humanDur(tc.d); got != tc.want {
				t.Fatalf("humanDur(%v) = %q, want %q", tc.d, got, tc.want)
			}
		})
	}
}

func TestScoreSigns(t *testing.T) {
	// Done scores must be non-positive (freshest ~0) while Blocked and Working
	// score upward with age. This is what keeps the three within-bucket rules apart.
	items := Inbox([]fleet.Session{
		sess("blocked", fleet.StateNeedsInput, 2*time.Minute),
		sess("done", fleet.StateDone, 2*time.Minute),
		sess("working", fleet.StateWorking, 2*time.Minute),
		sess("unknown", fleet.StateUnknown, 2*time.Minute),
	}, base)
	byID := map[string]Item{}
	for _, it := range items {
		byID[it.Session.ID] = it
	}
	if got := byID["blocked"].Score; got != 120 {
		t.Fatalf("blocked score = %d, want 120", got)
	}
	if got := byID["working"].Score; got != 120 {
		t.Fatalf("working score = %d, want 120", got)
	}
	if got := byID["done"].Score; got != -120 {
		t.Fatalf("done score = %d, want -120", got)
	}
	if got := byID["unknown"].Score; got != 0 {
		t.Fatalf("unknown score = %d, want 0", got)
	}
}

func TestCounts(t *testing.T) {
	tests := []struct {
		name string
		in   []fleet.Session
		want map[Bucket]int
	}{
		{
			name: "empty list has no entries",
			in:   nil,
			want: map[Bucket]int{},
		},
		{
			name: "one of each bucket",
			in: []fleet.Session{
				sess("a", fleet.StateNeedsInput, time.Minute),
				sess("b", fleet.StateDone, time.Minute),
				sess("c", fleet.StateWorking, time.Minute),
				sess("d", fleet.StateUnknown, time.Minute),
			},
			want: map[Bucket]int{BucketBlocked: 1, BucketDone: 1, BucketWorking: 1, BucketUnknown: 1},
		},
		{
			name: "both states of a bucket add up",
			in: []fleet.Session{
				sess("a", fleet.StateNeedsInput, time.Minute),
				sess("b", fleet.StateLimitReached, time.Minute),
				sess("c", fleet.StateIdle, time.Minute),
				sess("d", fleet.StateDone, time.Minute),
				sess("e", fleet.StateWorking, time.Minute),
				sess("f", fleet.StateWorking, time.Minute),
				sess("g", fleet.StateWorking, time.Minute),
				sess("h", fleet.StateWorking, time.Minute),
			},
			want: map[Bucket]int{BucketBlocked: 2, BucketDone: 2, BucketWorking: 4},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Counts(Inbox(tc.in, base))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Counts = %v, want %v", got, tc.want)
			}
			total := 0
			for _, n := range got {
				total += n
			}
			if total != len(tc.in) {
				t.Fatalf("counts total %d, want %d", total, len(tc.in))
			}
		})
	}
}

// TestInboxDoesNotMutateInput guards purity: callers re-poll into the same slice.
func TestInboxDoesNotMutateInput(t *testing.T) {
	in := []fleet.Session{
		sess("c", fleet.StateWorking, time.Minute),
		sess("a", fleet.StateNeedsInput, time.Minute),
		sess("b", fleet.StateDone, time.Minute),
	}
	before := make([]fleet.Session, len(in))
	copy(before, in)
	Inbox(in, base)
	if !reflect.DeepEqual(in, before) {
		t.Fatalf("Inbox mutated its input: %v", in)
	}
}

// TestWhyIgnoresBlankStateReason: a source that returns only whitespace has said
// nothing, and "Why is never empty" must mean never blank on screen.
func TestWhyIgnoresBlankStateReason(t *testing.T) {
	for _, reason := range []string{" ", "\t", "\n  \n"} {
		s := sess("x", fleet.StateNeedsInput, 4*time.Minute)
		s.StateReason = reason
		items := Inbox([]fleet.Session{s}, base)
		if got := items[0].Why; strings.TrimSpace(got) == "" {
			t.Fatalf("StateReason %q produced blank Why %q", reason, got)
		}
		if got := items[0].Why; got != "waiting 4m for input" {
			t.Fatalf("StateReason %q: Why = %q, want the synthesised line", reason, got)
		}
	}
}

// TestWhyTrimsStateReason: the source's wording wins, but not its stray padding.
func TestWhyTrimsStateReason(t *testing.T) {
	s := sess("x", fleet.StateNeedsInput, time.Minute)
	s.StateReason = "  rule prompt-pending fired\n"
	items := Inbox([]fleet.Session{s}, base)
	if items[0].Why != "rule prompt-pending fired" {
		t.Fatalf("Why = %q, want the trimmed reason", items[0].Why)
	}
}

// TestDoneWithoutTimestampSortsLast: "most recently finished first" must not
// promote a session that never reported when it finished. A zero stamp would
// otherwise read as age zero, i.e. freshest.
func TestDoneWithoutTimestampSortsLast(t *testing.T) {
	items := Inbox([]fleet.Session{
		{ID: "a-no-stamp", State: fleet.StateDone},
		{ID: "z-stale", State: fleet.StateIdle, LastChange: base.Add(-6 * time.Hour)},
		{ID: "m-fresh", State: fleet.StateDone, LastChange: base.Add(-time.Second)},
	}, base)
	want := []string{"m-fresh", "z-stale", "a-no-stamp"}
	if got := ids(items); !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if got := items[2].Score; got != unknownFinish {
		t.Fatalf("stampless Done score = %d, want unknownFinish %d", got, unknownFinish)
	}
}

// TestUnknownFinishStillBeatsEveryWorkingAndUnknownRow: the sentinel score is very
// negative, so guard that it cannot leak across bucket boundaries.
func TestUnknownFinishStillBeatsEveryWorkingAndUnknownRow(t *testing.T) {
	items := Inbox([]fleet.Session{
		{ID: "w", State: fleet.StateWorking, LastChange: base.Add(-9 * time.Hour)},
		{ID: "u", State: fleet.StateUnknown},
		{ID: "d", State: fleet.StateDone},
	}, base)
	want := []string{"d", "w", "u"}
	if got := ids(items); !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestScoreForIsTheOnlyOrderingRule(t *testing.T) {
	tests := []struct {
		name string
		b    Bucket
		st   time.Time
		age  time.Duration
		want int
	}{
		{"blocked ages upward", BucketBlocked, base, 90 * time.Second, 90},
		{"working ages upward", BucketWorking, base, 2 * time.Hour, 7200},
		{"done ages downward", BucketDone, base, 90 * time.Second, -90},
		{"done fresh is near zero", BucketDone, base, 0, 0},
		{"done stampless is the sentinel", BucketDone, time.Time{}, 0, unknownFinish},
		{"unknown is flat", BucketUnknown, base, 5 * time.Hour, 0},
		{"blocked stampless is zero", BucketBlocked, time.Time{}, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := scoreFor(tc.b, tc.st, tc.age); got != tc.want {
				t.Fatalf("scoreFor = %d, want %d", got, tc.want)
			}
		})
	}
}

// A source that explains itself at length must not become a 140-character list row.
// fleet.ClaudeSource's StateReason is exactly that case, and it reaches every session
// on a machine with no pane-level state source, so this is the common path, not an edge.
func TestWhyRejectsAnOverlongStateReason(t *testing.T) {
	long := "state from the Claude Code daemon listing (`claude agents --json`), which reports only busy/idle and cannot distinguish idle from needs_input"
	if len(long) <= whyMaxLen {
		t.Fatalf("fixture is not long enough to exercise the rule: %d <= %d", len(long), whyMaxLen)
	}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	items := Inbox([]fleet.Session{{
		ID:          "pid:1",
		State:       fleet.StateWorking,
		StateReason: long,
		StartedAt:   now.Add(-12 * time.Minute),
	}}, now)
	if len(items) != 1 {
		t.Fatalf("want 1 item, got %d", len(items))
	}
	got := items[0].Why
	if got == long {
		t.Error("Why used the overlong StateReason verbatim; it must synthesise instead")
	}
	if len(got) > whyMaxLen {
		t.Errorf("Why is %d chars, want <= %d: %q", len(got), whyMaxLen, got)
	}
	if got == "" {
		t.Error("Why must never be empty")
	}
	// The full provenance must survive for a detail view — nothing is lost.
	if items[0].Session.StateReason != long {
		t.Error("StateReason was mutated; the full reason must stay on the Session")
	}
}

// A short reason is still shown verbatim: the rule trims verbosity, not explanation.
func TestWhyKeepsAShortStateReason(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	items := Inbox([]fleet.Session{{
		ID: "pid:1", State: fleet.StateNeedsInput, StateReason: "comm=claude",
		StartedAt: now.Add(-time.Minute),
	}}, now)
	if items[0].Why != "comm=claude" {
		t.Errorf("want short reason verbatim, got %q", items[0].Why)
	}
}
