package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Dukotah/hv/internal/input"
	"github.com/Dukotah/hv/internal/pane"
	"github.com/Dukotah/hv/internal/session"
)

// Scrollback and copy mode.
//
// hv draws on the alternate screen and captures the mouse, so the terminal's
// own scrollback and its own selection are both gone the moment hv starts: the
// wheel does nothing, and dragging selects nothing. For a tool whose whole job
// is showing you what an agent said, that left no way to read anything that had
// scrolled off, and no way to copy an error out of a pane at all. The bindings
// existed and answered "scrollback is not wired yet".
//
// The design is a FROZEN view, on purpose. Entering copy mode asks the Manager
// for one snapshot of the pane — history plus the visible grid — and the view
// scrolls over that. The agent keeps running underneath and none of its new
// output moves the text under the cursor, which is the property that makes
// selecting possible at all; it is also the one form of a pane's history that
// an in-process Manager and a remote one can both hand over, so there is one
// viewer rather than two. Leaving returns to the live pane.

// scrollHistory is how many lines of history copy mode asks for.
const scrollHistory = 10000

// scrollMsg delivers the snapshot copy mode asked for.
type scrollMsg struct {
	sid   session.ID
	pane  session.PaneID
	lines []string
	// rows are the same lines as cells, for search and highlighting; cols is
	// the width they were taken at; searchable is how many of them a search
	// may read (all of them, except an alt-screen frame).
	rows       []pane.Row
	cols       int
	searchable int
	err        error
}

type scrollView struct {
	pane    session.PaneID
	lines   []string
	top     int // first visible line
	cur     int // cursor line
	sel     int // selection anchor, or -1
	loading bool

	rows       []pane.Row // lines as cells; see scrollMsg
	cols       int
	searchable int
	find       *scrollFind // the search, once / or ? was pressed
}

// enterScroll opens copy mode on the focused pane and fetches its history.
func (pv *paneView) enterScroll() tea.Cmd {
	if pv.mgr == nil || pv.sid == "" {
		return nil
	}
	sid, p := pv.target()
	mgr := pv.mgr
	if p == "" {
		pv.disp.SetMode(input.ModePassthrough)
		return nil
	}
	pv.copy = &scrollView{pane: p, sel: -1, loading: true}
	pv.status = ""
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = scrollMsg{sid: sid, pane: p, err: fmt.Errorf("scrollback unavailable: %v", r)}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		raw, err := mgr.Snapshot(ctx, sid, p, scrollHistory)
		if err != nil {
			return scrollMsg{sid: sid, pane: p, err: err}
		}
		snap, err := pane.DecodeSnapshot(raw)
		if err != nil {
			return scrollMsg{sid: sid, pane: p, err: err}
		}
		return scrollFromSnapshot(sid, p, snap)
	}
}

// setScroll installs a fetched history. A reply for a view the user has already
// left, or for another pane, is dropped.
func (pv *paneView) setScroll(msg scrollMsg) {
	sv := pv.copy
	if sv == nil || msg.sid != pv.sid || msg.pane != sv.pane {
		return
	}
	if msg.err != nil {
		pv.leaveScroll()
		pv.status = "scrollback: " + msg.err.Error()
		return
	}
	sv.loading = false
	sv.lines = msg.lines
	sv.rows, sv.cols, sv.searchable = msg.rows, msg.cols, msg.searchable
	sv.cur = len(sv.lines) - 1
	if sv.cur < 0 {
		sv.cur = 0
	}
	sv.top = sv.cur - pv.scrollPage() + 1
	sv.clamp(pv.scrollPage())
}

func (pv *paneView) leaveScroll() {
	pv.copy = nil
	pv.disp.SetMode(input.ModePassthrough)
	pv.full = true
	pv.scr.dirty = true
}

// scrollPage is how many history lines fit: the viewport less the status bar.
func (pv *paneView) scrollPage() int {
	if pv.h < 2 {
		return 1
	}
	return pv.h - 1
}

func (sv *scrollView) clamp(page int) {
	if n := len(sv.lines); sv.cur >= n {
		sv.cur = n - 1
	}
	if sv.cur < 0 {
		sv.cur = 0
	}
	if sv.cur < sv.top {
		sv.top = sv.cur
	}
	if sv.cur >= sv.top+page {
		sv.top = sv.cur - page + 1
	}
	if max := len(sv.lines) - page; sv.top > max {
		sv.top = max
	}
	if sv.top < 0 {
		sv.top = 0
	}
}

// scrollAct performs one copy-mode action.
func (pv *paneView) scrollAct(act input.Action) (paneAction, tea.Cmd) {
	sv := pv.copy
	if sv == nil {
		return paneStay, nil
	}
	page := pv.scrollPage()
	switch act {
	case input.ActScrollUp:
		sv.cur--
	case input.ActScrollDown:
		sv.cur++
	case input.ActScrollPageUp:
		sv.cur -= page
		sv.top -= page
	case input.ActScrollPageDown:
		sv.cur += page
		sv.top += page
	case input.ActScrollTop:
		sv.cur = 0
	case input.ActScrollBottom:
		sv.cur = len(sv.lines) - 1
	case input.ActSelectStart:
		if sv.sel >= 0 {
			sv.sel = -1
		} else {
			sv.sel = sv.cur
		}
	case input.ActSearchForward, input.ActSearchBackward:
		sv.openFind(act == input.ActSearchBackward)
	case input.ActSearchNext, input.ActSearchPrev:
		sv.stepFind(act == input.ActSearchPrev, page)
		return paneStay, nil
	case input.ActCopySelection:
		lo, hi := sv.cur, sv.cur
		if sv.sel >= 0 {
			lo, hi = min(sv.sel, sv.cur), max(sv.sel, sv.cur)
		}
		var text string
		if lo >= 0 && hi < len(sv.lines) {
			text = strings.Join(sv.lines[lo:hi+1], "\n")
		}
		pv.leaveScroll()
		if text == "" {
			pv.status = "nothing to copy"
			return paneStay, nil
		}
		n := hi - lo + 1
		pv.status = fmt.Sprintf("copied %d line(s) to the clipboard", n)
		// Both: the direct route where hv can reach the clipboard itself, and
		// OSC 52 for everywhere else (and for a session over SSH).
		nativeSetClipboard(text)
		return paneStay, tea.SetClipboard(text)
	}
	sv.clamp(page)
	return paneStay, nil
}

// scrollWheel moves the view by a wheel notch.
func (pv *paneView) scrollWheel(up bool) {
	sv := pv.copy
	if sv == nil {
		return
	}
	const notch = 3
	if up {
		sv.top -= notch
		sv.cur -= notch
	} else {
		sv.top += notch
		sv.cur += notch
	}
	sv.clamp(pv.scrollPage())
}

var (
	styScrollCur = lipgloss.NewStyle().Reverse(true)
	styScrollSel = lipgloss.NewStyle().Foreground(colInk).Background(colAccent)
)

// renderScroll draws the frozen history and its status line.
func (pv *paneView) renderScroll() string {
	sv := pv.copy
	page := pv.scrollPage()
	out := make([]string, 0, pv.h)
	if sv.loading {
		out = append(out, styDim.Render(truncate("reading scrollback...", pv.w)))
	}
	lo, hi := -1, -1
	if sv.sel >= 0 {
		lo, hi = min(sv.sel, sv.cur), max(sv.sel, sv.cur)
	}
	for i := sv.top; i < sv.top+page && i < len(sv.lines) && !sv.loading; i++ {
		base := styText
		switch {
		case i == sv.cur:
			base = styScrollCur
		case i >= lo && i <= hi:
			base = styScrollSel
		}
		if row, ok := sv.foundRow(i, pv.w, base); ok {
			out = append(out, row)
			continue
		}
		out = append(out, base.Render(padRight(truncate(sv.lines[i], pv.w), pv.w)))
	}
	for len(out) < page {
		out = append(out, "")
	}

	left := fmt.Sprintf("SCROLLBACK · %s · line %d of %d", pv.sessionLabel(), sv.cur+1, len(sv.lines))
	if sv.sel >= 0 {
		left += fmt.Sprintf(" · %d selected", hi-lo+1)
	}
	right := "j/k move · / search · space select · y copy · q back"
	if f := sv.find; f != nil {
		if f.editing {
			left, right = f.prompt(), "enter search · ctrl+r regex · esc cancel"
		} else if s := f.status(); s != "" {
			left += " · " + s
		}
	}
	status := left
	if displayWidth(left)+displayWidth(right)+2 <= pv.w {
		status = padRight(left, pv.w-displayWidth(right)) + right
	}
	out = append(out, styBlocked.Render(padRight(truncate(status, pv.w), pv.w)))
	return strings.Join(out, "\n")
}
