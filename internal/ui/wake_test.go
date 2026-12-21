package ui

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Issue #14: repaint on output, not on a tick.

// countingBackend counts Damage calls, which is the cost the issue is about.
type countingBackend struct {
	pane.PaneBackend
	damage atomic.Int64
}

func (c *countingBackend) Damage() []pane.Region {
	c.damage.Add(1)
	return c.PaneBackend.Damage()
}

// watchedView opens n panes on a Manager that streams events, with every
// backend counted, and paints the first (full) frame.
func watchedView(t *testing.T, n int) (*fakeManager, *paneView, map[session.PaneID]*countingBackend) {
	t.Helper()
	m := newFakeManager(t, n, 120, 40)
	m.events = make(chan session.Event, 64)
	counts := map[session.PaneID]*countingBackend{}
	for id, be := range m.backends {
		c := &countingBackend{PaneBackend: be}
		m.backends[id] = c
		counts[id] = c
	}
	pv := openView(t, m, 120, 40)
	t.Cleanup(pv.watch.close)
	pv.render()
	if m.subscribes != 1 {
		t.Fatalf("the view subscribed %d times; want 1", m.subscribes)
	}
	pv.render() // the frame after subscribing polls once; settle it
	for _, c := range counts {
		c.damage.Store(0)
	}
	return m, pv, counts
}

// printAt puts text on a fake pane's first row, as output would, damage
// included. (pane.Fake.Write only logs bytes; it renders nothing.)
func printAt(f *pane.Fake, s string) {
	for i, r := range s {
		f.SetCell(i, 0, pane.Cell{Content: string(r), Width: 1})
	}
}

func totalDamage(counts map[session.PaneID]*countingBackend) int64 {
	var n int64
	for _, c := range counts {
		n += c.damage.Load()
	}
	return n
}

// awaitWake runs the view's wait command, as the program would, and fails if
// no wakeup comes.
func awaitWake(t *testing.T, pv *paneView) {
	t.Helper()
	cmd := pv.watch.waitCmd()
	if cmd == nil {
		t.Fatal("no wait command (one already outstanding?)")
	}
	got := make(chan any, 1)
	go func() { got <- cmd() }()
	select {
	case msg := <-got:
		if _, ok := msg.(paneWakeMsg); !ok {
			t.Fatalf("wait returned %T", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no wakeup after output")
	}
}

func TestAScreenOfIdlePanesMakesNoDamageCalls(t *testing.T) {
	_, pv, counts := watchedView(t, 10)
	for range 30 { // a second of ticks
		pv.render()
	}
	if n := totalDamage(counts); n != 0 {
		t.Fatalf("ten idle panes cost %d Damage calls over 30 frames; want 0", n)
	}
}

func TestOutputWakesAFrameAndOnlyThatPaneIsRead(t *testing.T) {
	m, pv, counts := watchedView(t, 4)
	printAt(m.fake("c"), "hello from c")
	m.events <- session.Event{Kind: session.EventPaneOutput, Session: m.id, Pane: "c"}
	awaitWake(t, pv)
	out := ansi.Strip(pv.render())
	if !strings.Contains(out, "hello from c") {
		t.Fatalf("the output is not on the woken frame:\n%s", out)
	}
	if got := counts["c"].damage.Load(); got != 1 {
		t.Errorf("pane c asked for Damage %d times; want 1", got)
	}
	for id, c := range counts {
		if id != "c" && c.damage.Load() != 0 {
			t.Errorf("idle pane %s was asked for Damage %d times", id, c.damage.Load())
		}
	}
}

func TestAGapPollsTheWholeSessionOnce(t *testing.T) {
	m, pv, counts := watchedView(t, 3)
	m.events <- session.Event{Kind: session.EventResync, Session: m.id}
	awaitWake(t, pv)
	pv.render()
	for id, c := range counts {
		if c.damage.Load() != 1 {
			t.Errorf("after a gap, pane %s was read %d times; want 1", id, c.damage.Load())
		}
	}
	pv.render()
	if n := totalDamage(counts); n != 3 {
		t.Fatalf("the gap kept polling: %d calls over two frames; want 3", n)
	}
}

func TestAnEndedStreamFallsBackToPolling(t *testing.T) {
	m, pv, counts := watchedView(t, 2)
	close(m.events)
	awaitWake(t, pv)
	pv.render()
	pv.render()
	for id, c := range counts {
		if c.damage.Load() != 2 {
			t.Errorf("with no event stream, pane %s was read %d times over 2 frames; want 2", id, c.damage.Load())
		}
	}
}

func TestAManagerWithoutEventsIsPolledAsBefore(t *testing.T) {
	m := newFakeManager(t, 2, 80, 25) // Subscribe fails
	pv := openView(t, m, 80, 25)
	pv.render()
	printAt(m.fake("a"), "polled")
	if out := ansi.Strip(pv.render()); !strings.Contains(out, "polled") {
		t.Fatalf("a Manager with no event stream stopped being polled:\n%s", out)
	}
}

func TestOnlyOneWaitIsOutstanding(t *testing.T) {
	w := newPaneWatch()
	defer w.close()
	if w.waitCmd() == nil {
		t.Fatal("first wait refused")
	}
	if w.waitCmd() != nil {
		t.Fatal("a second wait was issued while the first is outstanding")
	}
}
