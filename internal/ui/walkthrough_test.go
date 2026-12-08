package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/session"
)

// Regressions from the real-ConPTY walk-through at 80x24 with a dozen agents.

// Symptom: the list showed proj01, proj10, proj11, proj12, proj02, ... while
// the tab strip (and alt+number) went proj01, proj02, ...: row 2 was tab 5.
func TestHvAgentsAreListedInTabOrder(t *testing.T) {
	mgr := newFakeManager(t, 1, 80, 24)
	m := ownedConsole(t, mgr)
	t0 := time.Now()
	var list []session.Info
	for i := 1; i <= 12; i++ {
		list = append(list, session.Info{
			ID: session.ID(fmt.Sprintf("s%d", i)), Name: fmt.Sprintf("proj%02d", i),
			Created: t0.Add(time.Duration(i) * time.Second),
		})
	}
	m.Update(ownersMsg{Sessions: list})
	items := m.visible()
	if len(items) != 12 {
		t.Fatalf("%d rows", len(items))
	}
	for i, it := range items {
		if want := fmt.Sprintf("proj%02d", i+1); it.Session.Name != want {
			t.Fatalf("row %d is %s, want %s (tab order)", i+1, it.Session.Name, want)
		}
	}
}

// Symptom: in the grid at 80 columns with a dozen agents the strip ended in
// "+…": the count of agents not shown was cut to nothing.
func TestTheGridSaysHowManyAgentsItLeftOut(t *testing.T) {
	for _, w := range []int{60, 80, 100, 160} {
		pv := newPaneView(nil, "test")
		pv.setSize(w, 24)
		for i := 1; i <= 12; i++ {
			pv.tabs = append(pv.tabs, paneTab{sid: session.ID(fmt.Sprintf("s%d", i)), name: fmt.Sprintf("proj%02d", i)})
		}
		pv.sid = "s1"
		pv.grid, pv.gridHidden = true, 8
		out := ansi.Strip(pv.renderTabs())
		if !strings.Contains(out, "+8") {
			t.Fatalf("w=%d: the strip does not say 8 are hidden: %q", w, out)
		}
		if displayWidth(out) > w {
			t.Fatalf("w=%d: strip is %d cells", w, displayWidth(out))
		}
	}
}
