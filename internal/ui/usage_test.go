package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/usage"
)

func TestDetailShowsWhatTheChatUsed(t *testing.T) {
	src := &stateSource{sessions: []fleet.Session{{ID: "a", Name: "api", State: fleet.StateWorking, StateReason: "r"}}}
	rep := &usage.Report{Tokens: usage.Tokens{Input: 1000, Output: 2500, CacheRead: 9_000_000}, Recent: 700}
	m := newModel(Options{Sources: []fleet.Source{src}, Usage: func(s fleet.Session, _ time.Time) *usage.Report { return rep }})
	m.annotator = nil
	show := func() string {
		next, _ := m.Update(m.scanCmd()())
		m = next.(*model)
		return ansi.Strip(m.renderPreview(70, 20))
	}
	if got := show(); !strings.Contains(got, "3.5k new tokens · 2.5k written · 700 in 5m") || strings.Contains(got, "stuck") {
		t.Fatalf("detail:\n%s", got)
	}
	rep.RepeatTool, rep.Repeats = "Bash", 7
	if got := show(); !strings.Contains(got, "may be stuck: same Bash call 7 times in a row") {
		t.Fatalf("no warning:\n%s", got)
	}
	rep = nil
	if got := show(); strings.Contains(got, "tokens") {
		t.Fatalf("usage shown for a chat with none:\n%s", got)
	}
}
