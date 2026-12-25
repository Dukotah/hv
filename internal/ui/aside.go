package ui

import (
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/aside"
	"github.com/Dukotah/hv/internal/rank"
)

// Ack and snooze in the Console (rank/aside.go has the rules, internal/aside
// the file).
//
// `m` sets the focused agent aside until its state changes; `z` and `Z`
// snooze it for a quarter of an hour or an hour. Pressing any of them on a
// row already set aside puts it back. A set-aside row is never hidden: it
// moves to the "set aside" section at the bottom, its reason starts with
// "seen" or "snoozed 12m", and it is not counted in `N WAITING`, the tab
// strip's count, or notifications.
//
// The marks are read from the cache file on every poll, so one set with
// `hv snooze` in another terminal shows here within a poll; a model built by
// a test has no path and keeps them in memory only.

// Snooze lengths for `z` and `Z`.
const (
	snoozeShort = 15 * time.Minute
	snoozeLong  = time.Hour
)

// asideNote remembers the status line a toggle wrote, so it can be taken
// down once it is no longer true.
type asideNote struct {
	text  string
	id    string // the session ID the line is about
	aside bool   // the line says the agent is set aside
}

// dropStaleAsideNote clears the status line m, z or Z wrote when the marks no
// longer agree with it: "api is back in the list" stayed on screen after
// `hv ack api` in another terminal set api aside again (v0.4.0 playtest).
func (m *model) dropStaleAsideNote() {
	n := m.asideNote
	if n.text == "" {
		return
	}
	if m.status != n.text {
		m.asideNote = asideNote{} // something else has the line now
		return
	}
	if _, marked := m.asides[n.id]; marked != n.aside {
		m.status = ""
		m.asideNote = asideNote{}
	}
}

// applyAsides re-reads the marks, moves the rows they hold for into the set
// aside bucket, and drops (and saves) the marks that no longer hold. It runs
// on each poll's fresh list, before mergeOwned.
func (m *model) applyAsides(now time.Time) {
	if m.asidePath != "" {
		if marks, err := aside.Load(m.asidePath); err == nil {
			m.asides = marks
		}
	}
	m.dropStaleAsideNote()
	if m.asides == nil {
		m.asides = aside.Marks{}
	}
	var ended []string
	m.items, ended = rank.SetAside(m.items, m.asides, now)
	changed := m.asides.Forget(ended...)
	if m.asides.DropExpired(now) {
		changed = true
	}
	if changed {
		m.saveAsides(now)
	}
	m.counts = rank.Counts(m.items)
}

// saveAsides writes the marks back, when there is a file. A failure is said
// in the status bar; the marks still apply in this Console.
func (m *model) saveAsides(now time.Time) {
	if m.asidePath == "" {
		return
	}
	if err := aside.Save(m.asidePath, m.asides, now); err != nil {
		m.status = "could not save what is set aside: " + err.Error()
	}
}

// toggleAside is `m`, `z` and `Z` on the focused row: set it aside (d == 0
// is until its state changes), or put it back when it already is.
func (m *model) toggleAside(items []rank.Item, d time.Duration) tea.Cmd {
	it, ok := focusedItem(items, m.focusID)
	if !ok {
		return nil
	}
	now := time.Now()
	if m.asides == nil {
		m.asides = aside.Marks{}
	}
	name := m.label(it.Session)
	if it.Aside != nil {
		m.asides.Forget(it.Session.ID)
		m.saveAsides(now)
		if m.status == "" {
			m.status = name + " is back in the list"
			m.asideNote = asideNote{text: m.status, id: it.Session.ID}
		}
		// The row's bucket and reason came from the mark; only a fresh rank
		// can give them back.
		return m.scanCmd()
	}
	kind := rank.AsideAck
	if d > 0 {
		kind = rank.AsideSnooze
	}
	a, err := rank.NewAside(it.Session, kind, d, now)
	if err != nil {
		m.status = "cannot set " + name + " aside: " + err.Error()
		return nil
	}
	if sid, ok := m.ownedSession(it.Session); ok {
		a.Session = string(sid)
	}
	m.asides[a.ID] = a
	m.saveAsides(now)
	m.items, _ = rank.SetAside(m.items, m.asides, now)
	m.counts = rank.Counts(m.items)
	if m.status == "" {
		if kind == rank.AsideSnooze {
			m.status = "snoozed " + name + " until " + a.Until.Format("15:04") + ", or until its state changes"
		} else {
			m.status = name + " set aside until its state changes"
		}
		m.asideNote = asideNote{text: m.status, id: a.ID, aside: true}
	}
	return nil
}
