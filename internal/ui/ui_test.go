package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
)

func item(id, name, cwd string, b rank.Bucket) rank.Item {
	return rank.Item{
		Session: fleet.Session{ID: id, Name: name, CWD: cwd, Kind: fleet.KindBackground, Attachable: true},
		Bucket:  b,
		Why:     "because",
	}
}

func ids(items []rank.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Session.ID)
	}
	return out
}

func TestFuzzyMatch(t *testing.T) {
	tests := []struct {
		name, pattern, target string
		want                  bool
	}{
		{"empty pattern matches", "", "anything", true},
		{"exact", "crm", "crm", true},
		{"subsequence", "crm", "cubby-crm", true},
		{"scattered subsequence", "cby", "cubby", true},
		{"case insensitive", "CRM", "cubby-crm", true},
		{"wrong order fails", "mrc", "crm", false},
		{"missing rune fails", "crmx", "cubby-crm", false},
		{"longer than target fails", "crmcrm", "crm", false},
		{"empty target with pattern fails", "a", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := fuzzyMatch(tc.pattern, tc.target)
			if ok != tc.want {
				t.Fatalf("fuzzyMatch(%q, %q) = %v, want %v", tc.pattern, tc.target, ok, tc.want)
			}
		})
	}
}

func TestFuzzyMatchScoring(t *testing.T) {
	tests := []struct {
		name          string
		pattern       string
		better, worse string
	}{
		{"contiguous beats scattered", "crm", "crm-app", "c-r-m-x"},
		{"boundary beats mid-word", "crm", "work/crm", "sacrament"},
		{"earlier beats later", "crm", "crm/deep/path", "deep/path/nested/crm"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, okB := fuzzyMatch(tc.pattern, tc.better)
			w, okW := fuzzyMatch(tc.pattern, tc.worse)
			if !okB || !okW {
				t.Fatalf("both must match: %v %v", okB, okW)
			}
			if b <= w {
				t.Fatalf("expected %q (%d) to outscore %q (%d)", tc.better, b, tc.worse, w)
			}
		})
	}
}

func TestFilterItems(t *testing.T) {
	items := []rank.Item{
		item("a", "crm", "/home/u/cubby-crm", rank.BucketBlocked),
		item("b", "marina", "/home/u/marina-booking", rank.BucketWorking),
		item("c", "", "/home/u/webapp", rank.BucketDone),
	}
	tests := []struct {
		name, query string
		want        []string
	}{
		{"empty keeps all in rank order", "", []string{"a", "b", "c"}},
		{"blank keeps all", "   ", []string{"a", "b", "c"}},
		{"name match", "crm", []string{"a"}},
		{"cwd match", "weba", []string{"c"}},
		{"subsequence across both", "mrn", []string{"b"}},
		{"no match", "zzzz", []string{}},
		{"shared substring keeps rank order", "o", []string{"a", "b", "c"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ids(filterItems(items, tc.query))
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestResolveFocusSurvivesReorder(t *testing.T) {
	before := []rank.Item{
		item("a", "a", "/a", rank.BucketBlocked),
		item("b", "b", "/b", rank.BucketDone),
		item("c", "c", "/c", rank.BucketWorking),
	}
	// Same sessions, re-ranked: b is now first.
	after := []rank.Item{
		item("b", "b", "/b", rank.BucketBlocked),
		item("c", "c", "/c", rank.BucketDone),
		item("a", "a", "/a", rank.BucketWorking),
	}

	idx, id := resolveFocus(before, "c")
	if idx != 2 || id != "c" {
		t.Fatalf("before: got (%d,%q), want (2,\"c\")", idx, id)
	}
	idx, id = resolveFocus(after, "c")
	if id != "c" {
		t.Fatalf("focus must stay pinned to the ID, got %q", id)
	}
	if idx != 1 {
		t.Fatalf("cursor should follow the row to its new index, got %d", idx)
	}
}

func TestResolveFocusEdges(t *testing.T) {
	items := []rank.Item{item("a", "a", "/a", rank.BucketBlocked), item("b", "b", "/b", rank.BucketDone)}
	tests := []struct {
		name, pinned string
		wantIdx      int
		wantID       string
	}{
		{"known id", "b", 1, "b"},
		{"unknown id falls to top", "gone", 0, "a"},
		{"empty pin falls to top", "", 0, "a"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idx, id := resolveFocus(items, tc.pinned)
			if idx != tc.wantIdx || id != tc.wantID {
				t.Fatalf("got (%d,%q), want (%d,%q)", idx, id, tc.wantIdx, tc.wantID)
			}
		})
	}
	if idx, id := resolveFocus(nil, "a"); idx != -1 || id != "" {
		t.Fatalf("empty list: got (%d,%q), want (-1,\"\")", idx, id)
	}
}

func TestMoveFocus(t *testing.T) {
	items := []rank.Item{
		item("a", "a", "/a", rank.BucketBlocked),
		item("b", "b", "/b", rank.BucketDone),
		item("c", "c", "/c", rank.BucketWorking),
	}
	tests := []struct {
		name, pinned string
		delta        int
		want         string
	}{
		{"down", "a", 1, "b"},
		{"up", "c", -1, "b"},
		{"clamps at top, no wrap", "a", -1, "a"},
		{"clamps at bottom, no wrap", "c", 1, "c"},
		{"big jump to top", "c", -99, "a"},
		{"big jump to bottom", "a", 99, "c"},
		{"unknown pin starts at top then moves", "gone", 1, "b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := moveFocus(items, tc.pinned, tc.delta); got != tc.want {
				t.Fatalf("moveFocus(%q, %d) = %q, want %q", tc.pinned, tc.delta, got, tc.want)
			}
		})
	}
	if got := moveFocus(nil, "a", 1); got != "" {
		t.Fatalf("empty list should yield no focus, got %q", got)
	}
}

func TestJumpMarks(t *testing.T) {
	var many []rank.Item
	for i := 0; i < 12; i++ {
		many = append(many, item(string(rune('a'+i)), "n", "/n", rank.BucketWorking))
	}
	marks := jumpMarks(many)
	if len(marks) != maxMarks {
		t.Fatalf("expected %d marks, got %d", maxMarks, len(marks))
	}
	if marks[0] != "a" || marks[8] != "i" {
		t.Fatalf("marks bound to the wrong rows: %v", marks)
	}

	tests := []struct {
		name   string
		items  []rank.Item
		digit  int
		want   string
		wantOK bool
	}{
		{"first row", many, 1, "a", true},
		{"ninth row", many, 9, "i", true},
		{"zero is not a mark", many, 0, "", false},
		{"ten is out of range", many, 10, "", false},
		{"short list", many[:2], 3, "", false},
		{"empty list", nil, 1, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := markFor(tc.items, tc.digit)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("markFor(%d) = (%q,%v), want (%q,%v)", tc.digit, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestJumpMarksRebindAfterReorder(t *testing.T) {
	before := []rank.Item{item("a", "a", "/a", rank.BucketBlocked), item("b", "b", "/b", rank.BucketDone)}
	after := []rank.Item{item("b", "b", "/b", rank.BucketBlocked), item("a", "a", "/a", rank.BucketDone)}
	if id, _ := markFor(before, 1); id != "a" {
		t.Fatalf("mark 1 before = %q", id)
	}
	if id, _ := markFor(after, 1); id != "b" {
		t.Fatalf("mark 1 must re-bind to the current top row, got %q", id)
	}
}

func TestMapKey(t *testing.T) {
	tests := []struct {
		name, key, text string
		mode            mode
		want            keyCmd
	}{
		{"j moves down", "j", "j", modeList, keyCmd{Action: actDown}},
		{"k moves up", "k", "k", modeList, keyCmd{Action: actUp}},
		{"arrow down", "down", "", modeList, keyCmd{Action: actDown}},
		{"arrow up", "up", "", modeList, keyCmd{Action: actUp}},
		{"enter activates", "enter", "", modeList, keyCmd{Action: actActivate}},
		{"n is new", "n", "n", modeList, keyCmd{Action: actNew}},
		{"s is stop", "s", "s", modeList, keyCmd{Action: actStop}},
		{"r is respawn", "r", "r", modeList, keyCmd{Action: actRespawn}},
		{"slash filters", "/", "/", modeList, keyCmd{Action: actFilter}},
		{"g groups", "g", "g", modeList, keyCmd{Action: actGroup}},
		{"question helps", "?", "?", modeList, keyCmd{Action: actHelp}},
		{"q quits", "q", "q", modeList, keyCmd{Action: actQuit}},
		{"ctrl+c quits", "ctrl+c", "", modeList, keyCmd{Action: actQuit}},
		{"digit is a mark", "3", "3", modeList, keyCmd{Action: actMark, Mark: 3}},
		{"nine is a mark", "9", "9", modeList, keyCmd{Action: actMark, Mark: 9}},
		{"zero is not a mark", "0", "0", modeList, keyCmd{Action: actNone}},
		{"home is top", "home", "", modeList, keyCmd{Action: actTop}},
		{"end is bottom", "end", "", modeList, keyCmd{Action: actBottom}},
		{"esc clears filter", "esc", "", modeList, keyCmd{Action: actClear}},
		{"unknown key does nothing", "f7", "", modeList, keyCmd{Action: actNone}},

		{"filter types", "a", "a", modeFilter, keyCmd{Action: actTextRune, Text: "a"}},
		{"filter takes j as text", "j", "j", modeFilter, keyCmd{Action: actTextRune, Text: "j"}},
		{"filter takes q as text", "q", "q", modeFilter, keyCmd{Action: actTextRune, Text: "q"}},
		{"filter esc cancels", "esc", "", modeFilter, keyCmd{Action: actTextCancel}},
		{"filter enter accepts", "enter", "", modeFilter, keyCmd{Action: actTextAccept}},
		{"filter backspace", "backspace", "", modeFilter, keyCmd{Action: actTextBackspace}},
		{"filter arrows still navigate", "down", "", modeFilter, keyCmd{Action: actDown}},
		{"filter ctrl+c still quits", "ctrl+c", "", modeFilter, keyCmd{Action: actQuit}},

		{"prompt types", "x", "x", modePrompt, keyCmd{Action: actTextRune, Text: "x"}},
		{"prompt arrows do nothing", "down", "", modePrompt, keyCmd{Action: actNone}},
		{"prompt enter accepts", "enter", "", modePrompt, keyCmd{Action: actTextAccept}},

		{"help closes on question", "?", "?", modeHelp, keyCmd{Action: actHelp}},
		{"help closes on esc", "esc", "", modeHelp, keyCmd{Action: actHelp}},
		{"help swallows stop", "s", "s", modeHelp, keyCmd{Action: actNone}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mapKey(tc.key, tc.text, tc.mode)
			if got != tc.want {
				t.Fatalf("mapKey(%q,%q,%d) = %+v, want %+v", tc.key, tc.text, tc.mode, got, tc.want)
			}
		})
	}
}

// TestFocusPinnedAcrossPoll drives the model the way a poll does: the ranked list
// comes back in a different order and the selection must not move.
func TestFocusPinnedAcrossPoll(t *testing.T) {
	m := newModel(Options{})
	m.items = []rank.Item{
		item("a", "a", "/a", rank.BucketBlocked),
		item("b", "b", "/b", rank.BucketDone),
	}
	m.focusID = "b"

	reordered := scanResult{
		At: time.Now(),
		Items: []rank.Item{
			item("b", "b", "/b", rank.BucketBlocked),
			item("a", "a", "/a", rank.BucketWorking),
		},
		Count: map[rank.Bucket]int{rank.BucketBlocked: 1, rank.BucketWorking: 1},
	}
	if _, _ = m.Update(scanMsg(reordered)); m.focusID != "b" {
		t.Fatalf("focus moved under the user's hand: %q", m.focusID)
	}

	// Session b disappears: focus falls to the top row, never to a stale ID.
	gone := scanResult{At: time.Now(), Items: []rank.Item{item("a", "a", "/a", rank.BucketWorking)}}
	if _, _ = m.Update(scanMsg(gone)); m.focusID != "a" {
		t.Fatalf("focus after disappearance = %q, want a", m.focusID)
	}
}

// TestDegradeKeepsLastGoodFleet is the never-blank-the-list rule.
func TestDegradeKeepsLastGoodFleet(t *testing.T) {
	m := newModel(Options{})
	good := scanResult{At: time.Now(), Items: []rank.Item{item("a", "a", "/a", rank.BucketBlocked)}, Count: map[rank.Bucket]int{rank.BucketBlocked: 1}}
	m.Update(scanMsg(good))

	bad := scanResult{At: time.Now(), Err: errors.New("claude agents: exit 1")}
	m.Update(scanMsg(bad))

	if len(m.items) != 1 || m.items[0].Session.ID != "a" {
		t.Fatalf("errored poll blanked the list: %v", ids(m.items))
	}
	if m.scanErr == nil {
		t.Fatal("scan error must be surfaced in the status bar")
	}
	if m.counts[rank.BucketBlocked] != 1 {
		t.Fatalf("counts should survive a failed poll, got %v", m.counts)
	}
	// Rendering must not panic with a stale fleet and an error.
	m.width, m.height = 120, 30
	if m.render() == "" {
		t.Fatal("render produced nothing")
	}
}

func TestKeyNavigationThroughModel(t *testing.T) {
	m := newModel(Options{})
	m.items = []rank.Item{
		item("a", "a", "/a", rank.BucketBlocked),
		item("b", "b", "/b", rank.BucketDone),
		item("c", "c", "/c", rank.BucketWorking),
	}
	m.focusID = "a"

	press := func(code rune, text string) {
		m.Update(tea.KeyPressMsg(tea.Key{Code: code, Text: text}))
	}
	press('j', "j")
	if m.focusID != "b" {
		t.Fatalf("j should move down, got %q", m.focusID)
	}
	press('3', "3")
	if m.focusID != "c" {
		t.Fatalf("mark 3 should jump to the third row, got %q", m.focusID)
	}
	press('k', "k")
	if m.focusID != "b" {
		t.Fatalf("k should move up, got %q", m.focusID)
	}
	press('g', "g")
	if m.grouped {
		t.Fatal("g should toggle grouping off")
	}
	press('/', "/")
	if m.mode != modeFilter {
		t.Fatal("/ should open the filter")
	}
	press('c', "c")
	if m.filter != "c" {
		t.Fatalf("filter = %q", m.filter)
	}
	if m.focusID != "c" {
		t.Fatalf("filtering to one row should pin that row, got %q", m.focusID)
	}
	m.Update(tea.KeyPressMsg(tea.Key{Code: 27})) // esc
	if m.mode != modeList || m.filter != "" {
		t.Fatalf("esc should cancel the filter, mode=%d filter=%q", m.mode, m.filter)
	}
}

// --- scan / merge ---

type fakeSource struct {
	name     string
	sessions []fleet.Session
	err      error
	panics   bool
}

func (f fakeSource) Name() string { return f.name }
func (f fakeSource) Scan(ctx context.Context) ([]fleet.Session, error) {
	if f.panics {
		panic("boom")
	}
	return f.sessions, f.err
}

func TestScanOnceCollectsAndSurvivesBadSources(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name    string
		sources []fleet.Source
		wantN   int
		wantErr bool
	}{
		{
			name:    "healthy source",
			sources: []fleet.Source{fakeSource{name: "claude", sessions: []fleet.Session{{ID: "a", State: fleet.StateNeedsInput}}}},
			wantN:   1,
		},
		{
			name: "partial result plus error",
			sources: []fleet.Source{
				fakeSource{name: "claude", sessions: []fleet.Session{{ID: "a", State: fleet.StateWorking}}, err: errors.New("truncated")},
			},
			wantN:   1,
			wantErr: true,
		},
		{
			name: "panicking source does not stop the others",
			sources: []fleet.Source{
				fakeSource{name: "bad", panics: true},
				fakeSource{name: "good", sessions: []fleet.Session{{ID: "a", State: fleet.StateIdle}}},
			},
			wantN:   1,
			wantErr: true,
		},
		{name: "no sources", sources: nil, wantN: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := scanOnce(context.Background(), tc.sources, now, nil)
			if len(res.Items) != tc.wantN {
				t.Fatalf("items = %d, want %d", len(res.Items), tc.wantN)
			}
			if tc.wantErr && res.Err == nil {
				t.Fatal("expected an error to report")
			}
			if res.Count == nil {
				t.Fatal("counts must never be nil")
			}
		})
	}
}

// TestScanOnceFoldsSourcesThroughFleetMerge pins the fold to fleet.Merge's
// documented rules rather than to a copy of them living in this package: a
// coarse source listed first, a precise one second, and the precise one may
// upgrade State without blanking what the first source knew, without taking
// Attachable away, and without producing a second row for the same session.
func TestScanOnceFoldsSourcesThroughFleetMerge(t *testing.T) {
	start := time.Unix(1700000000, 0)
	now := start.Add(time.Hour)

	daemon := fakeSource{name: "claude", sessions: []fleet.Session{{
		ID: "3a5c638e", Name: "crm", CWD: "/home/u/crm", Kind: fleet.KindBackground,
		PID: 1234, State: fleet.StateIdle, StartedAt: start, Attachable: true,
	}}}
	// A process scan cannot know the daemon's short id and reports pid:N. It also
	// has no opinion on Kind, Name or Attachable, and must not impose one.
	harness := fakeSource{name: "harness", sessions: []fleet.Session{{
		ID: "pid:1234", PID: 1234, State: fleet.StateNeedsInput,
		StateReason: "prompt rule matched", Harness: "claude-code",
	}}}

	res := scanOnce(context.Background(), []fleet.Source{daemon, harness}, now, nil)
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("PID-keyed enrichment produced %d rows, want 1: %v", len(res.Items), ids(res.Items))
	}
	got := res.Items[0].Session
	if got.ID != "3a5c638e" {
		t.Fatalf("ID must stay the one actions take, got %q", got.ID)
	}
	if got.State != fleet.StateNeedsInput || got.StateReason != "prompt rule matched" {
		t.Fatalf("precise source must win on state: %+v", got)
	}
	if got.Name != "crm" || got.CWD != "/home/u/crm" || !got.StartedAt.Equal(start) {
		t.Fatalf("emptiness won over knowledge: %+v", got)
	}
	if got.Kind != fleet.KindBackground || !got.Attachable {
		t.Fatalf("a later source may not take Attach away: %+v", got)
	}
	if res.Items[0].Bucket != rank.BucketBlocked {
		t.Fatalf("needs_input belongs in the loud bucket, got %q", res.Items[0].Bucket)
	}
	if res.Count[rank.BucketBlocked] != 1 {
		t.Fatalf("counts = %v", res.Count)
	}
}

// TestScanOnceRanksBlockedFirst checks the Console shows rank's order, not the
// order the sources happened to answer in.
func TestScanOnceRanksBlockedFirst(t *testing.T) {
	now := time.Unix(1700000000, 0)
	src := fakeSource{name: "claude", sessions: []fleet.Session{
		{ID: "w", State: fleet.StateWorking, StartedAt: now.Add(-9 * time.Hour)},
		{ID: "d", State: fleet.StateIdle, LastChange: now.Add(-time.Minute)},
		{ID: "b", State: fleet.StateNeedsInput, LastChange: now.Add(-time.Minute)},
	}}
	res := scanOnce(context.Background(), []fleet.Source{src}, now, nil)
	if got := ids(res.Items); len(got) != 3 || got[0] != "b" {
		t.Fatalf("blocked must outrank a long-running worker, got %v", got)
	}
}

// --- presentation helpers ---

func TestCountsLine(t *testing.T) {
	tests := []struct {
		name   string
		counts map[rank.Bucket]int
		want   string
	}{
		{"empty", map[rank.Bucket]int{}, "nothing running"},
		{"all buckets in significance order", map[rank.Bucket]int{
			rank.BucketWorking: 4, rank.BucketBlocked: 2, rank.BucketDone: 1,
		}, "2 waiting · 1 ready · 4 working"},
		{"zeroes omitted", map[rank.Bucket]int{rank.BucketWorking: 3}, "3 working"},
		{"unknown last", map[rank.Bucket]int{rank.BucketUnknown: 1, rank.BucketBlocked: 1}, "1 waiting · 1 unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := countsLine(tc.counts); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestElapsed(t *testing.T) {
	now := time.Unix(1700000000, 0)
	tests := []struct {
		name string
		s    fleet.Session
		want string
	}{
		{"no timestamps", fleet.Session{}, "-"},
		{"seconds", fleet.Session{LastChange: now.Add(-30 * time.Second)}, "30s"},
		{"minutes", fleet.Session{LastChange: now.Add(-5 * time.Minute)}, "5m"},
		{"hours", fleet.Session{LastChange: now.Add(-90 * time.Minute)}, "1h30m"},
		{"days", fleet.Session{LastChange: now.Add(-50 * time.Hour)}, "2d02h"},
		{"falls back to StartedAt", fleet.Session{StartedAt: now.Add(-time.Minute)}, "1m"},
		{"lower bound, seconds", fleet.Session{LastChange: now.Add(-2 * time.Second), ChangeAtLeast: true}, "2s+"},
		{"lower bound, hours", fleet.Session{LastChange: now.Add(-23*time.Hour - 59*time.Minute), ChangeAtLeast: true}, "23h+"},
		{"lower bound, days", fleet.Session{LastChange: now.Add(-50 * time.Hour), ChangeAtLeast: true}, "2d+"},
		{"clock skew clamps", fleet.Session{LastChange: now.Add(time.Hour)}, "0s"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := elapsed(tc.s, now); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		in   string
		w    int
		want string
	}{
		{"short", 10, "short"},
		{"exactly10!", 10, "exactly10!"},
		{"truncate me", 5, "trun…"},
		{"x", 0, ""},
		{"xyz", 1, "…"},
	}
	for _, tc := range tests {
		if got := truncate(tc.in, tc.w); got != tc.want {
			t.Fatalf("truncate(%q,%d) = %q, want %q", tc.in, tc.w, got, tc.want)
		}
	}
}

func TestScrollWindowKeepsFocusVisible(t *testing.T) {
	var lines []line
	for i := 0; i < 20; i++ {
		lines = append(lines, line{text: "row", rowIdx: i})
	}
	tests := []struct {
		name    string
		focus   int
		height  int
		wantLen int
	}{
		{"fits", 0, 30, 20},
		{"top", 0, 5, 5},
		{"middle", 10, 5, 5},
		{"bottom", 19, 5, 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := scrollWindow(lines, tc.focus, tc.height)
			if len(got) != tc.wantLen {
				t.Fatalf("len = %d, want %d", len(got), tc.wantLen)
			}
			if tc.wantLen < 20 {
				found := false
				for _, l := range got {
					if l.rowIdx == tc.focus {
						found = true
					}
				}
				if !found {
					t.Fatalf("focus row %d scrolled out of the window", tc.focus)
				}
			}
		})
	}
}

func TestRenderIsSafeInEveryMode(t *testing.T) {
	m := newModel(Options{})
	m.items = []rank.Item{
		item("a", "needs-you", "/home/u/crm", rank.BucketBlocked),
		item("b", "quiet", "/home/u/webapp", rank.BucketWorking),
	}
	m.items[1].Session.Kind = fleet.KindInteractive
	m.counts = map[rank.Bucket]int{rank.BucketBlocked: 1, rank.BucketWorking: 1}
	m.focusID = "a"

	sizes := [][2]int{{120, 40}, {80, 24}, {40, 10}, {1, 1}}
	modes := []mode{modeList, modeFilter, modePrompt, modeHelp}
	for _, sz := range sizes {
		for _, md := range modes {
			m.width, m.height, m.mode = sz[0], sz[1], md
			if out := m.render(); out == "" {
				t.Fatalf("render empty at %v mode %d", sz, md)
			}
		}
	}
	// Empty fleet, filtered to nothing, still renders.
	m.mode, m.items, m.filter = modeList, nil, "zzz"
	if m.render() == "" {
		t.Fatal("render empty with no sessions")
	}
}

func TestActivateWithoutRunnerDoesNotPanic(t *testing.T) {
	m := newModel(Options{})
	m.items = []rank.Item{item("a", "a", "/a", rank.BucketBlocked)}
	m.focusID = "a"
	// Attachable background session, nil runner: must return no command, not panic.
	if cmd := m.activate(); cmd != nil {
		t.Fatal("expected no command with a nil runner")
	}

	// Interactive, no tmux target: explains itself instead of acting.
	m.items[0].Session.Kind = fleet.KindInteractive
	m.items[0].Session.Attachable = false
	if cmd := m.activate(); cmd != nil {
		t.Fatal("interactive session with no tmux target must do nothing")
	}
	if m.status == "" {
		t.Fatal("the status bar must say why nothing happened")
	}
}

func TestNewModelDefaults(t *testing.T) {
	tests := []struct {
		name string
		in   int
		want time.Duration
	}{
		{"zero means two seconds", 0, 2 * time.Second},
		{"negative means two seconds", -5, 2 * time.Second},
		{"explicit honoured", 5, 5 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := newModel(Options{PollSeconds: tc.in}).poll; got != tc.want {
				t.Fatalf("poll = %v, want %v", got, tc.want)
			}
		})
	}
}

// --- runner wiring ---

// recRunner records calls and reports whether each one arrived with a live,
// deadlined context, which is the only way to see that the UI honours its own
// timeouts instead of accepting a ctx and dropping it.
type recRunner struct {
	calls     []string
	deadlined []string
	logs      string
	logCalls  int
	err       error
}

func (r *recRunner) note(verb string, ctx context.Context) {
	r.calls = append(r.calls, verb)
	if _, ok := ctx.Deadline(); ok {
		r.deadlined = append(r.deadlined, verb)
	}
}

func (r *recRunner) Attach(ctx context.Context, s fleet.Session) error {
	r.note("attach", ctx)
	return r.err
}

func (r *recRunner) New(ctx context.Context, cwd, prompt string) (string, error) {
	r.note("new", ctx)
	return "newid", r.err
}

func (r *recRunner) Stop(ctx context.Context, s fleet.Session) error {
	r.note("stop", ctx)
	return r.err
}

func (r *recRunner) Respawn(ctx context.Context, s fleet.Session) error {
	r.note("respawn", ctx)
	return r.err
}

func (r *recRunner) Logs(ctx context.Context, s fleet.Session, lines int) (string, error) {
	r.note("logs", ctx)
	r.logCalls++
	return r.logs, r.err
}

func (r *recRunner) Jump(ctx context.Context, s fleet.Session) error {
	r.note("jump", ctx)
	return r.err
}

func drain(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a command")
	}
	return cmd()
}

func TestStopAndRespawnReachTheRunnerWithADeadline(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  rune
		verb string
	}{
		{"stop", 's', "stop"},
		{"respawn", 'r', "respawn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &recRunner{}
			m := newModel(Options{Runner: r})
			m.items = []rank.Item{item("a", "a", "/a", rank.BucketBlocked)}
			m.focusID = "a"

			_, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: tc.key, Text: string(tc.key)}))
			msg, ok := drain(t, cmd).(actionMsg)
			if !ok {
				t.Fatalf("want actionMsg, got %T", msg)
			}
			if msg.Verb != tc.verb || msg.Err != nil {
				t.Fatalf("got %+v", msg)
			}
			if len(r.calls) != 1 || r.calls[0] != tc.verb {
				t.Fatalf("runner calls = %v", r.calls)
			}
			if len(r.deadlined) != 1 {
				t.Fatalf("%s was called with a context carrying no deadline", tc.verb)
			}
			if m.status == "" {
				t.Fatal("the status bar must say what is happening")
			}
		})
	}
}

func TestRunnerErrorBecomesStatusNotAPanic(t *testing.T) {
	r := &recRunner{err: errors.New("no job matching")}
	m := newModel(Options{Runner: r})
	m.items = []rank.Item{item("a", "a", "/a", rank.BucketBlocked)}
	m.focusID = "a"

	_, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: 's', Text: "s"}))
	msg := drain(t, cmd).(actionMsg)
	// The failure travels back as a message; applying it must report, and must
	// re-scan so the screen agrees with reality.
	if next := m.applyAction(msg); next == nil {
		t.Fatal("a completed action must trigger a re-scan")
	}
	if !strings.Contains(m.status, "stop failed") {
		t.Fatalf("status = %q", m.status)
	}
}

func TestNilRunnerSaysSoInsteadOfPanicking(t *testing.T) {
	for _, key := range []rune{'s', 'r'} {
		m := newModel(Options{})
		m.items = []rank.Item{item("a", "a", "/a", rank.BucketBlocked)}
		m.focusID = "a"
		_, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: key, Text: string(key)}))
		if cmd != nil {
			t.Fatalf("%c with no runner must not produce a command", key)
		}
		if m.status == "" {
			t.Fatalf("%c with no runner must explain itself", key)
		}
	}
}

func TestPreviewOnlyAsksBackgroundSessionsAndRepollsOnScan(t *testing.T) {
	r := &recRunner{logs: "hello\n"}
	m := newModel(Options{Runner: r})

	// Interactive sessions are never asked: `claude logs` rejects them.
	inter := item("i", "i", "/i", rank.BucketBlocked)
	inter.Session.Kind = fleet.KindInteractive
	inter.Session.Attachable = false
	res := scanResult{At: time.Now(), Items: []rank.Item{inter}, Count: map[rank.Bucket]int{rank.BucketBlocked: 1}}
	if _, cmd := m.Update(scanMsg(res)); cmd != nil {
		t.Fatal("an interactive session must not be asked for logs")
	}

	// A background session is asked once when focus lands on it...
	bg := item("b", "b", "/b", rank.BucketBlocked)
	res = scanResult{At: time.Now(), Items: []rank.Item{bg}, Count: map[rank.Bucket]int{rank.BucketBlocked: 1}}
	_, cmd := m.Update(scanMsg(res))
	got, ok := drain(t, cmd).(logsMsg)
	if !ok || got.ID != "b" || got.Text != "hello\n" {
		t.Fatalf("logs msg = %+v (ok=%v)", got, ok)
	}
	m.Update(got)
	if m.logText != "hello\n" {
		t.Fatalf("preview text = %q", m.logText)
	}

	// ...and again on the next poll, so an actively printing session does not go
	// stale while focus sits on it. The text already on screen survives the wait.
	r.logs = "hello\nworld\n"
	_, cmd = m.Update(scanMsg(res))
	if m.logText != "hello\n" {
		t.Fatalf("repoll blanked the pane before the new tail arrived: %q", m.logText)
	}
	got = drain(t, cmd).(logsMsg)
	m.Update(got)
	if m.logText != "hello\nworld\n" {
		t.Fatalf("preview did not refresh: %q", m.logText)
	}
	if r.logCalls != 2 {
		t.Fatalf("logs called %d times, want 2", r.logCalls)
	}
	for _, v := range r.deadlined {
		if v == "logs" {
			return
		}
	}
	t.Fatal("Logs must be called with a deadline: it may never block the UI")
}

func TestLateLogsForAnotherSessionAreIgnored(t *testing.T) {
	m := newModel(Options{})
	m.logID, m.logText = "b", "current"
	m.Update(logsMsg{ID: "a", Text: "stale output from the row we left"})
	if m.logText != "current" {
		t.Fatalf("a late reply for another session overwrote the pane: %q", m.logText)
	}
}

func TestKeysAreIgnoredWhileTheTerminalIsHandedOff(t *testing.T) {
	r := &recRunner{}
	m := newModel(Options{Runner: r})
	m.items = []rank.Item{item("a", "a", "/a", rank.BucketBlocked)}
	m.focusID = "a"
	m.attaching = true
	if _, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: 's', Text: "s"})); cmd != nil {
		t.Fatal("keystrokes belong to the child while attached")
	}
	if len(r.calls) != 0 {
		t.Fatalf("runner was called during a handoff: %v", r.calls)
	}
	// The attach result releases the lock again.
	m.applyAction(actionMsg{Verb: "attach", ID: "a"})
	if m.attaching {
		t.Fatal("attach must release the keyboard when it returns")
	}
}

// TestRenderEmitsNoSlicedEscapes guards the styled-string-truncation trap: cutting
// a lipgloss-rendered string by rune count can slice an ANSI sequence in half and
// spray the escape over the terminal.
func TestRenderEmitsNoSlicedEscapes(t *testing.T) {
	m := newModel(Options{})
	m.items = []rank.Item{item("a", "needs-you", "/home/u/a-fairly-long-project-path", rank.BucketBlocked)}
	m.counts = map[rank.Bucket]int{rank.BucketBlocked: 1}
	m.focusID = "a"

	check := func(out string) {
		t.Helper()
		for i := 0; i < len(out); i++ {
			if out[i] != 0x1b {
				continue
			}
			rest := out[i+1:]
			if !strings.HasPrefix(rest, "[") {
				t.Fatalf("escape not followed by CSI at %d: %q", i, out)
			}
			end := strings.IndexFunc(rest[1:], func(r rune) bool {
				return r != ';' && (r < '0' || r > '9')
			})
			if end < 0 || rest[1+end] != 'm' {
				t.Fatalf("unterminated escape sequence at %d: %q", i, out)
			}
		}
	}
	for _, sz := range [][2]int{{200, 50}, {90, 24}, {40, 10}, {20, 8}, {1, 1}} {
		m.width, m.height = sz[0], sz[1]
		check(m.render())
	}
	// The empty-list and nothing-matches messages render through fill, which is
	// where a styled string used to be cut.
	m.items, m.filter = nil, "zzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	for _, sz := range [][2]int{{20, 8}, {40, 10}, {120, 30}} {
		m.width, m.height = sz[0], sz[1]
		check(m.render())
	}
}

// TestSectionHeaderCountsTheRowsItLabels catches the header that keeps claiming
// the whole-fleet tally while a filter hides most of its rows.
func TestSectionHeaderCountsTheRowsItLabels(t *testing.T) {
	m := newModel(Options{})
	m.items = []rank.Item{
		item("a", "crm", "/home/u/crm", rank.BucketBlocked),
		item("b", "marina", "/home/u/marina", rank.BucketBlocked),
		item("c", "webapp", "/home/u/webapp", rank.BucketBlocked),
	}
	m.counts = map[rank.Bucket]int{rank.BucketBlocked: 3}
	m.focusID = "a"
	m.width, m.height = 120, 30

	if out := m.render(); !strings.Contains(out, "WAITING ON YOU (3)") {
		t.Fatalf("unfiltered header should count 3:\n%s", out)
	}
	m.filter = "crm"
	out := m.render()
	if !strings.Contains(out, "WAITING ON YOU (1)") {
		t.Fatalf("filtered header must count the rows it labels:\n%s", out)
	}
	// The footer is the fleet summary and must not shrink with the filter.
	if !strings.Contains(out, "3 waiting") {
		t.Fatalf("footer should still summarise the whole fleet:\n%s", out)
	}
}

func TestGroupToggleRemovesSectionHeaders(t *testing.T) {
	m := newModel(Options{})
	m.items = []rank.Item{item("a", "a", "/a", rank.BucketBlocked), item("b", "b", "/b", rank.BucketWorking)}
	m.counts = map[rank.Bucket]int{rank.BucketBlocked: 1, rank.BucketWorking: 1}
	m.focusID = "a"
	m.width, m.height = 120, 30
	if !strings.Contains(m.render(), "WAITING ON YOU") {
		t.Fatal("grouped view should show section headers")
	}
	m.Update(tea.KeyPressMsg(tea.Key{Code: 'g', Text: "g"}))
	if strings.Contains(m.render(), "WAITING ON YOU") {
		t.Fatal("g should drop the section headers")
	}
}
