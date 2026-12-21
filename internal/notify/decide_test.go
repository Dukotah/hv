package notify

import (
	"testing"
	"time"
)

var t0 = time.Unix(1_700_000_000, 0)

// poll is one step of a scenario: at second `at`, these observations.
type poll struct {
	at  int
	obs []Observation
}

func ob(id string, st Status) Observation { return Observation{ID: id, Name: id, Status: st} }

func fg(o Observation) Observation { o.Foreground = true; return o }

// run feeds the polls to Decide in order and returns how many notifications
// each session got.
func run(p Policy, polls []poll) map[string]int {
	var mem Memory
	got := map[string]int{}
	for _, pl := range polls {
		var ns []Notification
		mem, ns = Decide(mem, pl.obs, t0.Add(time.Duration(pl.at)*time.Second), p)
		for _, n := range ns {
			got[n.ID]++
		}
	}
	return got
}

func TestShortTurnBetweenPolls(t *testing.T) {
	idle := ob("s", StatusFinished)
	done := idle
	done.CompletedPromptAt = t0.Add(time.Second)
	stale := done
	stale.CompletedPromptAt = t0
	for _, tc := range []struct {
		name    string
		before  []Observation
		after   Observation
		enabled bool
		want    int
	}{
		{"between polls", []Observation{idle}, done, true, 1},
		{"seen working", []Observation{ob("s", StatusOther)}, done, true, 1},
		{"first sight", nil, done, true, 0},
		{"restored idle", []Observation{ob("s", StatusUnknown)}, idle, true, 0},
		{"old prompt", []Observation{idle}, stale, true, 0},
		{"foreground", []Observation{idle}, fg(done), true, 0},
		{"disabled", []Observation{idle}, done, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := run(Policy{Finished: tc.enabled}, []poll{{0, tc.before}, {2, []Observation{tc.after}}, {130, []Observation{tc.after}}})
			if got["s"] != tc.want {
				t.Fatalf("got %d notifications, want %d", got["s"], tc.want)
			}
		})
	}
}

func TestPromptDuringPoll(t *testing.T) {
	idle := ob("s", StatusFinished)
	done := idle
	done.CompletedPromptAt = t0.Add(50 * time.Millisecond)
	for _, tc := range []struct {
		name  string
		first Observation
		want  int
	}{
		{"prompt after hook snapshot", idle, 1},
		{"completion already in first snapshot", done, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The watcher reads hooks before it finishes reading panes.
			mem, _ := Decide(Memory{}, []Observation{tc.first}, t0.Add(100*time.Millisecond), Policy{Finished: true, PollStartedAt: t0})
			mem, got := Decide(mem, []Observation{done}, t0.Add(2*time.Second), Policy{Finished: true})
			if len(got) != tc.want {
				t.Fatalf("got %d notifications, want %d", len(got), tc.want)
			}
			if _, again := Decide(mem, []Observation{done}, t0.Add(3*time.Minute), Policy{Finished: true}); len(again) != 0 {
				t.Fatal("notified again after the rate limit expired")
			}
		})
	}
}

func TestDecide(t *testing.T) {
	W, O, F, U := StatusWaiting, StatusOther, StatusFinished, StatusUnknown

	// Ten waiting/working flaps inside one minute, from a session that was
	// working when the watcher started.
	var flaps []poll
	flaps = append(flaps, poll{0, []Observation{ob("a", O)}})
	for i := 0; i < 10; i++ {
		flaps = append(flaps,
			poll{1 + 6*i, []Observation{ob("a", W)}},
			poll{4 + 6*i, []Observation{ob("a", O)}})
	}

	tests := []struct {
		name   string
		policy Policy
		polls  []poll
		want   map[string]int
	}{
		{
			name:  "working to waiting notifies",
			polls: []poll{{0, []Observation{ob("a", O)}}, {2, []Observation{ob("a", W)}}},
			want:  map[string]int{"a": 1},
		},
		{
			name:  "flapping ten times in a minute notifies once",
			polls: flaps,
			want:  map[string]int{"a": 1},
		},
		{
			name: "already waiting when hv starts does not notify",
			polls: []poll{
				{0, []Observation{ob("a", W)}},
				{2, []Observation{ob("a", W)}},
				{4, []Observation{ob("a", W)}},
			},
			want: map[string]int{},
		},
		{
			name: "the foreground session does not notify",
			polls: []poll{
				{0, []Observation{ob("a", O), ob("b", O)}},
				{2, []Observation{fg(ob("a", W)), ob("b", W)}},
			},
			want: map[string]int{"b": 1},
		},
		{
			name: "looking away later does not replay the transition",
			polls: []poll{
				{0, []Observation{ob("a", O)}},
				{2, []Observation{fg(ob("a", W))}},
				{4, []Observation{ob("a", W)}},
			},
			want: map[string]int{},
		},
		{
			name: "an unknown reading is not a transition",
			polls: []poll{
				{0, []Observation{ob("a", W)}},
				{2, []Observation{ob("a", U)}},
				{4, []Observation{ob("a", W)}},
			},
			want: map[string]int{},
		},
		{
			name: "after the window it may notify again",
			polls: []poll{
				{0, []Observation{ob("a", O)}},
				{2, []Observation{ob("a", W)}},
				{10, []Observation{ob("a", O)}},
				{2 + 121, []Observation{ob("a", W)}},
			},
			want: map[string]int{"a": 2},
		},
		{
			name: "finishing notifies only when asked",
			polls: []poll{
				{0, []Observation{ob("a", O)}},
				{2, []Observation{ob("a", F)}},
			},
			want: map[string]int{},
		},
		{
			name:   "working to finished notifies with Finished",
			policy: Policy{Finished: true},
			polls: []poll{
				{0, []Observation{ob("a", O)}},
				{2, []Observation{ob("a", F)}},
			},
			want: map[string]int{"a": 1},
		},
		{
			name:   "answering a question is not finishing",
			policy: Policy{Finished: true},
			polls: []poll{
				{0, []Observation{ob("a", W)}},
				{2, []Observation{ob("a", F)}},
			},
			want: map[string]int{},
		},
		{
			name: "a new session that needs you is news",
			polls: []poll{
				{0, nil},
				{2, []Observation{ob("new", W)}},
			},
			want: map[string]int{"new": 1},
		},
		{
			name:   "a new session that appears idle has not finished anything",
			policy: Policy{Finished: true},
			polls: []poll{
				{0, nil},
				{2, []Observation{ob("restored", F)}},
			},
			want: map[string]int{},
		},
		{
			name:   "nor one that reads unknown while it starts, then idle",
			policy: Policy{Finished: true},
			polls: []poll{
				{0, nil},
				{2, []Observation{ob("restored", U)}},
				{4, []Observation{ob("restored", F)}},
			},
			want: map[string]int{},
		},
		{
			name:   "a new session seen working then finishing does notify",
			policy: Policy{Finished: true},
			polls: []poll{
				{0, nil},
				{2, []Observation{ob("new", U)}},
				{4, []Observation{ob("new", O)}},
				{6, []Observation{ob("new", F)}},
			},
			want: map[string]int{"new": 1},
		},
		{
			name: "a new session that reads unknown first and then needs you is news",
			polls: []poll{
				{0, nil},
				{2, []Observation{ob("new", U)}},
				{4, []Observation{ob("new", W)}},
			},
			want: map[string]int{"new": 1},
		},
		{
			name: "a session missing from one poll is not new when it returns",
			polls: []poll{
				{0, []Observation{ob("a", W)}},
				{2, nil}, // a broken source, say
				{4, []Observation{ob("a", W)}},
			},
			want: map[string]int{},
		},
		{
			name: "each session has its own window",
			polls: []poll{
				{0, []Observation{ob("a", O), ob("b", O)}},
				{2, []Observation{ob("a", W), ob("b", O)}},
				{3, []Observation{ob("a", W), ob("b", W)}},
			},
			want: map[string]int{"a": 1, "b": 1},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := run(tc.policy, tc.polls)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for id, n := range tc.want {
				if got[id] != n {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestDecideIsPure: the memory handed in is never changed, so a caller can
// replay a poll.
func TestDecideIsPure(t *testing.T) {
	mem, _ := Decide(Memory{}, []Observation{ob("a", StatusOther)}, t0, Policy{})
	_, ns1 := Decide(mem, []Observation{ob("a", StatusWaiting)}, t0.Add(time.Second), Policy{})
	_, ns2 := Decide(mem, []Observation{ob("a", StatusWaiting)}, t0.Add(time.Second), Policy{})
	if len(ns1) != 1 || len(ns2) != 1 {
		t.Fatalf("replaying a poll gave %d then %d", len(ns1), len(ns2))
	}
}

func TestDecideForgetsLongGoneSessions(t *testing.T) {
	mem, _ := Decide(Memory{}, []Observation{ob("a", StatusWaiting)}, t0, Policy{})
	mem, _ = Decide(mem, nil, t0.Add(forgetAfter+time.Second), Policy{})
	if len(mem.seen) != 0 {
		t.Fatalf("memory still holds %v", mem.seen)
	}
}

func TestTitle(t *testing.T) {
	if got := (Notification{Name: "api", Status: StatusWaiting}).Title(); got != "api is waiting on you" {
		t.Fatal(got)
	}
	if got := (Notification{ID: "s1", Status: StatusFinished}).Title(); got != "s1 finished" {
		t.Fatal(got)
	}
}
