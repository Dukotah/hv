package ui

// grid.go — every agent on one screen.
//
// The pane view shows one session. That is the right default, and it is also
// why hv felt like a tab bar: to see what a second agent was doing you had to
// leave the first. The grid tiles the screen with one tile per agent, each a
// live view of that agent's focused pane, with the keyboard on one of them.
//
// It is a mode of the pane view, not a second renderer. A tile is a paneSlot
// like any other, so the damage-driven paint, the borders, the cursor, the
// mouse hit-testing and the input dispatcher are the code that already runs for
// splits. What differs is where the slot table comes from (every session,
// rather than one session's panes) and what focus means (which tile, rather
// than which pane the session says).
//
// Each agent is resized to its tile. That is unavoidable — a terminal program
// draws for the size it is told — and it is the same thing a split does.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
)

// The smallest tile worth drawing, border included. Below this an agent's
// prompt box does not fit and the tile is noise.
const (
	gridMinW = 34
	gridMinH = 8
)

// gridSlotID is a tile's slot id. Pane ids are only unique within a session,
// so a tile is named after its session instead.
func gridSlotID(sid session.ID) session.PaneID { return session.PaneID("grid:" + string(sid)) }

// gridRects tiles outer for n agents and returns one rectangle per agent that
// fits, in reading order. It is as square as it can be, and a short last row
// is stretched so no part of the screen is left empty.
func gridRects(outer pane.Region, n int) []pane.Region {
	if n < 1 || outer.Width < 1 || outer.Height < 1 {
		return nil
	}
	maxCols := max(1, outer.Width/gridMinW)
	maxRows := max(1, outer.Height/gridMinH)
	cols := 1
	for cols*cols < n {
		cols++
	}
	cols = min(cols, maxCols)
	rows := min((n+cols-1)/cols, maxRows)
	k := min(n, cols*rows)
	rows = (k + cols - 1) / cols

	out := make([]pane.Region, 0, k)
	y := outer.Y
	for r := 0; r < rows; r++ {
		h := (outer.Y + outer.Height - y) / (rows - r)
		inRow := cols
		if r == rows-1 {
			inRow = k - r*cols
		}
		x := outer.X
		for c := 0; c < inRow; c++ {
			w := (outer.X + outer.Width - x) / (inRow - c)
			out = append(out, pane.Region{X: x, Y: y, Width: w, Height: h})
			x += w
		}
		y += h
	}
	return out
}

// openGrid switches the view to the grid with the keyboard on focus.
func (pv *paneView) openGrid(focus session.ID) {
	pv.open(focus)
	pv.grid = true
	pv.gridSig = ""
	pv.slots = nil
	pv.dispFor = ""
}

// syncGrid is sync for the grid: one List instead of one Get.
func (pv *paneView) syncGrid(ctx context.Context) {
	list, err := pv.managerList(ctx)
	if err != nil {
		pv.err = err
		return
	}
	pv.err = nil
	pv.gridList = sortedSessions(list)
	for i := range pv.gridList {
		in := &pv.gridList[i]
		in.Panes = in.ActivePanes()
	}
	pv.primed = true
	sid, pid := pv.target()
	pv.gridPick()
	// A tile keeps its session ID when another client changes the pane
	// behind it. Help can defer the next grid paint, so refresh the slot
	// now and force the next key to bind to the new backend.
	if active, _ := gridPane(pv.info); sid != pv.sid || pid != active.ID {
		pv.resetBeforeWorkspaceChange()
		pv.buildGridSlots()
	}
}

func (pv *paneView) managerList(ctx context.Context) (list []session.Info, err error) {
	defer func() {
		if r := recover(); r != nil {
			list, err = nil, fmt.Errorf("session list unavailable: %v", r)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return pv.mgr.List(ctx)
}

// gridPick keeps pv.sid and pv.info pointing at a session that exists. The
// focused agent ending must not leave the keyboard pointing at nothing.
func (pv *paneView) gridPick() {
	for _, in := range pv.gridList {
		if in.ID == pv.sid {
			if !sameShape(pv.info, in) {
				pv.full = true
			}
			pv.info = in
			return
		}
	}
	pv.full = true
	if len(pv.gridList) == 0 {
		pv.info = session.Info{}
		return
	}
	pv.sid, pv.info = pv.gridList[0].ID, pv.gridList[0]
}

// gridFocus moves the keyboard to another agent's tile.
func (pv *paneView) gridFocus(sid session.ID) {
	if sid == "" || sid == pv.sid {
		return
	}
	pv.sid = sid
	pv.gridPick()
	// Another client may have moved the pane behind this tile while it
	// was unfocused. A queued key can arrive before the grid paints.
	pv.resetBeforeWorkspaceChange()
	if pv.primed {
		pv.buildGridSlots()
	}
	pv.status = ""
}

// gridStep moves the keyboard to the next or previous agent, wrapping.
func (pv *paneView) gridStep(delta int) {
	n := len(pv.gridList)
	if n == 0 {
		return
	}
	at := 0
	for i, in := range pv.gridList {
		if in.ID == pv.sid {
			at = i
		}
	}
	pv.gridFocus(pv.gridList[((at+delta)%n+n)%n].ID)
}

// A split behind a zoom changes tree focus but not the keyboard target.
func gridPane(in session.Info) (session.PaneInfo, bool) {
	if in.Zoomed != "" {
		for _, p := range in.Panes {
			if p.ID == in.Zoomed {
				return p, true
			}
		}
	}
	for _, p := range in.Panes {
		if p.ID == in.Focused {
			return p, true
		}
	}
	if len(in.Panes) > 0 {
		return in.Panes[0], true
	}
	return session.PaneInfo{}, false
}

// buildGridSlots is buildSlots for the grid: one slot per agent that fits.
func (pv *paneView) buildGridSlots() bool {
	list := pv.gridList
	rects := gridRects(pv.outer(), len(list))
	k := len(rects)
	// When they do not all fit, slide the window so the focused one is in it.
	start := 0
	for i, in := range list {
		if in.ID == pv.sid && i >= k {
			start = i - k + 1
		}
	}
	pv.gridHidden = len(list) - k
	pv.note = ""

	slots := make([]paneSlot, 0, k)
	for i := 0; i < k; i++ {
		in := list[start+i]
		pi, ok := gridPane(in)
		s := paneSlot{
			id: gridSlotID(in.ID), sid: in.ID, info: pi,
			outer: rects[i], content: borderInset(rects[i]),
			caption: pv.gridCaption(in, start+i),
		}
		if ok && pv.mgr != nil {
			s.be = pv.backendOf(in.ID, pi.ID)
		}
		if s.be != nil {
			s.cols, s.rows = s.be.Size()
		}
		slots = append(slots, s)
	}
	if !sameSlots(pv.slots, slots) {
		pv.full = true
	}
	pv.slots = slots
	return len(slots) > 0
}

// gridCaption is a tile's border label: the tab number, the agent's name and
// its state, so a tile can be matched to its tab without counting.
func (pv *paneView) gridCaption(in session.Info, idx int) string {
	name := in.Name
	if name == "" {
		name = string(in.ID)
	}
	mark := ""
	for _, t := range pv.tabs {
		if t.sid != in.ID {
			continue
		}
		switch t.bucket {
		case rank.BucketBlocked:
			mark = " ! needs you"
		case rank.BucketWorking:
			mark = " ● working"
		case rank.BucketDone:
			mark = " ✓ ready"
		}
	}
	extra := ""
	if n := len(in.Panes); n > 1 {
		extra = fmt.Sprintf(" · %d panes", n)
	}
	return fmt.Sprintf("%d %s%s%s", idx+1, name, mark, extra)
}

// target is the session and pane a Manager call about "the focused pane"
// means. In the grid the slot id is not a pane id, so it is read off the slot.
func (pv *paneView) target() (session.ID, session.PaneID) {
	if !pv.grid {
		return pv.sid, pv.focused()
	}
	if s, ok := pv.slot(pv.focused()); ok {
		return s.sid, s.info.ID
	}
	return pv.sid, ""
}

// gridSizes is the size each visible agent should be: the inside of its tile.
func (pv *paneView) gridSizes() map[session.ID][2]int {
	pv.buildSlots()
	out := make(map[session.ID][2]int, len(pv.slots))
	for _, s := range pv.slots {
		if s.content.Width > 0 && s.content.Height > 0 {
			out[s.sid] = [2]int{s.content.Width, s.content.Height}
		}
	}
	return out
}

func gridSignature(sizes map[session.ID][2]int) string {
	parts := make([]string, 0, len(sizes))
	for sid, sz := range sizes {
		parts = append(parts, fmt.Sprintf("%s=%dx%d", sid, sz[0], sz[1]))
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

// gridStale reports whether the tiles have changed since their sizes were last
// sent to the Manager: an agent started, one ended, or the focus slid the
// window. Called on the Update goroutine.
func (pv *paneView) gridStale() bool {
	if !pv.grid || pv.mgr == nil || pv.w < 1 || pv.h < 1 {
		return false
	}
	return gridSignature(pv.gridSizes()) != pv.gridSig
}

// gridResizeCmd tells every visible agent the size of its tile. The sizes are
// computed here, on the Update goroutine; only the Manager calls run in the Cmd.
func (pv *paneView) gridResizeCmd() tea.Cmd {
	if pv.mgr == nil {
		return nil
	}
	sizes := pv.gridSizes()
	pv.gridSig = gridSignature(sizes)
	mgr, client := pv.mgr, pv.client
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = paneMsg{Verb: "resize", Err: fmt.Errorf("resize unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// One agent that ended between the list and here must not put an error
		// on screen: only say so when nothing could be resized at all.
		var first error
		ok := 0
		for sid, sz := range sizes {
			if err := mgr.Resize(ctx, sid, client, sz[0], sz[1]); err != nil {
				if first == nil {
					first = err
				}
				continue
			}
			ok++
		}
		if ok > 0 || len(sizes) == 0 {
			first = nil
		}
		return paneMsg{Verb: "resize", Err: first}
	}
}
