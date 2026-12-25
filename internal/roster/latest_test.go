package roster

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/layout"
)

// noListing is a Claude listing that is not available, so restore tests do
// not run the real `claude agents`.
func noListing() fleet.Source {
	return &fleet.ClaudeSource{Run: func(context.Context) ([]byte, error) { return nil, context.DeadlineExceeded }}
}

// twoPanes is a split session with two Claude panes in dir, the first with
// conversation id first and the second with second ("" for unknown).
func twoPanes(dir, first, second string) Entry {
	return Entry{
		Name: "alpha",
		Panes: []Pane{
			{ID: "a", Dir: dir, Command: []string{"claude", "--dangerously-skip-permissions"}, SessionID: first},
			{ID: "b", Dir: dir, Command: []string{"claude", "--dangerously-skip-permissions"}, SessionID: second},
		},
		Layout: &layout.WorkspaceDoc{Root: &layout.NodeDoc{ID: "@1", Orient: layout.Columns, Ratio: 0.5,
			A: &layout.NodeDoc{ID: "a"}, B: &layout.NodeDoc{ID: "b"}}},
	}
}

func restoreOne(t *testing.T, e Entry) SessionResult {
	t.Helper()
	b := NewRestoreBatch([]Entry{e})
	b.source = noListing()
	return b.BringSession(context.Background(), e, fakeMux(t), 80, 24)
}

// TestTwoUnknownPanesInOneFolderDoNotShareAConversation is #106: without
// hooks neither pane's conversation is known, and `--continue` in both would
// reopen the folder's latest twice. The first continues it; the second starts
// fresh and says why, and neither is reported as something it is not.
func TestTwoUnknownPanesInOneFolderDoNotShareAConversation(t *testing.T) {
	dir := t.TempDir()
	claudeConversations(t, dir, idA, idB)
	res := restoreOne(t, twoPanes(dir, "", ""))

	p1, p2 := res.Panes[0], res.Panes[1]
	if p1.Outcome != Back || !reflect.DeepEqual(p1.Command, []string{"claude", "--dangerously-skip-permissions", "--continue"}) {
		t.Fatalf("pane 1: %+v", p1)
	}
	if p2.Outcome != Fresh || !reflect.DeepEqual(p2.Command, []string{"claude", "--dangerously-skip-permissions"}) {
		t.Fatalf("pane 2: %+v, want a fresh start", p2)
	}
	line := p2.String()
	for _, want := range []string{"started fresh", "could not be told apart from " + p1.Label} {
		if !strings.Contains(line, want) {
			t.Errorf("pane 2 says %q, want %q in it", line, want)
		}
	}
	if got, want := res.Partial(), "alpha: 1 of 2 panes back, 1 started fresh"; got != want {
		t.Fatalf("Partial = %q, want %q", got, want)
	}
	if res.Count(Failed) != 0 {
		t.Fatalf("a fresh start is not a failure: %+v", res)
	}
}

// TestAnUnknownPaneDoesNotContinueAnotherPanesConversation: one pane's id is
// known, and the folder's latest conversation is that one. Continuing it in
// the other pane would open it twice, whichever order the panes start in.
func TestAnUnknownPaneDoesNotContinueAnotherPanesConversation(t *testing.T) {
	dir := t.TempDir()
	claudeConversations(t, dir, idA) // the only, so the latest
	res := restoreOne(t, twoPanes(dir, "", idA))

	p1, p2 := res.Panes[0], res.Panes[1]
	if p1.Outcome != Fresh || !strings.Contains(p1.Notice, "latest conversation is "+p2.Label+"'s") {
		t.Fatalf("pane 1: %+v (%s)", p1, p1)
	}
	if p2.Outcome != Back || !reflect.DeepEqual(p2.Command, []string{"claude", "--dangerously-skip-permissions", "--resume", idA}) {
		t.Fatalf("pane 2: %+v", p2)
	}
}

// TestKnownIDsComeBackAsTheirOwn: with both ids known (hooks, or Claude
// Code's pid files) each pane resumes its own and nothing starts fresh.
func TestKnownIDsComeBackAsTheirOwn(t *testing.T) {
	dir := t.TempDir()
	claudeConversations(t, dir, idA, idB)
	res := restoreOne(t, twoPanes(dir, idA, idB))
	for i, id := range []string{idA, idB} {
		p := res.Panes[i]
		if p.Outcome != Back || p.Command[len(p.Command)-1] != id {
			t.Fatalf("pane %d: %+v, want --resume %s", i+1, p, id)
		}
	}
	if res.Partial() != "" {
		t.Fatalf("Partial = %q", res.Partial())
	}
}

// TestUnknownPanesInDifferentFoldersBothContinue: the rule is per folder.
// Two one-pane sessions in two folders each continue their own folder's.
func TestUnknownPanesInDifferentFoldersBothContinue(t *testing.T) {
	d1, d2 := t.TempDir(), t.TempDir()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	claudeConversationsIn(t, cfg, d1, idA)
	claudeConversationsIn(t, cfg, d2, idB)
	lost := []Entry{
		{Name: "one", Dir: d1, Command: []string{"claude"}},
		{Name: "two", Dir: d2, Command: []string{"claude"}},
		{Name: "three", Dir: d1, Command: []string{"claude"}},
	}
	b := NewRestoreBatch(lost)
	b.source = noListing()
	m := fakeMux(t)
	var got []Outcome
	for _, e := range lost {
		got = append(got, b.BringSession(context.Background(), e, m, 80, 24).Panes[0].Outcome)
	}
	if want := []Outcome{Back, Back, Fresh}; !reflect.DeepEqual(got, want) {
		t.Fatalf("outcomes %v, want %v", got, want)
	}
}
