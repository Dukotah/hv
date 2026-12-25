package ui

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/notify"
	"github.com/Dukotah/hv/internal/overseer"
	"github.com/Dukotah/hv/internal/rank"
)

// The Console's half of notifications (the daemon's is cmd/hv/notifier.go).
//
// While the Console is open it is the one that notifies: it knows which agent
// is in front of the user, and that one never notifies; it can ring the
// terminal bell; and it sees every agent the scan finds, not only the ones the
// daemon runs. Its handshake tells the daemon so, and the daemon keeps quiet.

// consoleNotifier is the Console's notification state between polls.
type consoleNotifier struct {
	// live is set by Run, so a model built by a test never rings or puts a
	// toast on the desktop of whoever runs the tests; a test that wants to
	// see notifications sets send instead.
	live bool
	mem  notify.Memory
	// checked/desktopOK: whether a desktop notifier exists here, looked up
	// once.
	checked, desktopOK bool
	// send delivers a desktop notification; a field so tests can capture
	// it instead of putting a toast on the desktop of whoever runs them.
	send func(context.Context, notify.Notification) error
	// health logs a failed send once and records it for `hv config`; Run
	// gives it the status file, a test's model keeps it in memory.
	health *notify.Health
	// failed is the last failed send's error, shown on the settings screen;
	// "" once one succeeds.
	failed string
}

// notifyHealthMsg says desktop notifications started failing (err) or work
// again (nil). It is sent only when that changes.
type notifyHealthMsg struct{ err error }

// noteHealth shows a change in whether desktop notifications work.
func (m *model) noteHealth(msg notifyHealthMsg) {
	if msg.err == nil {
		m.notifier.failed = ""
		return
	}
	// One line: a notifier's error carries its output, which can span several.
	m.notifier.failed = strings.Join(strings.Fields(msg.err.Error()), " ")
	m.status = "desktop notification failed: " + m.notifier.failed
}

// notifyScan runs after each poll: it compares the fleet with the last one and
// returns the command that delivers whatever deserves a notification.
func (m *model) notifyScan(at time.Time) tea.Cmd {
	n := &m.notifier
	mode, _ := m.cfg.NotifyMode()
	var ns []notify.Notification
	n.mem, ns = notify.Decide(n.mem, m.notifyObservations(), time.Now(),
		notify.Policy{Finished: m.cfg.NotifiesFinished(), PollStartedAt: at})
	if len(ns) == 0 || mode == config.NotifyOff || (!n.live && n.send == nil) {
		return nil
	}

	bell := mode == config.NotifyBell || mode == config.NotifyBoth
	desktop := mode == config.NotifyDesktop || mode == config.NotifyBoth
	if desktop && n.send == nil {
		if !n.checked {
			n.checked, n.desktopOK = true, notify.Available()
			if !n.desktopOK {
				m.status = "no desktop notifier on this machine: hv rings the terminal bell instead"
			}
		}
		if !n.desktopOK {
			desktop, bell = false, true
		}
	}

	var cmds []tea.Cmd
	if bell {
		cmds = append(cmds, tea.Raw(notify.BellSeq))
	}
	if desktop {
		send := n.send
		if send == nil {
			send = notify.Send
		}
		if n.health == nil {
			n.health = &notify.Health{By: "console"}
		}
		h := n.health
		cmds = append(cmds, func() tea.Msg {
			var out tea.Msg
			for _, x := range ns {
				err := send(context.Background(), x)
				if h.Record(err) {
					out = notifyHealthMsg{err: err}
				}
			}
			return out
		})
	}
	return tea.Batch(cmds...)
}

// notifyObservations is the fleet as notify sees it. The agent open in the
// pane view is the foreground one.
func (m *model) notifyObservations() []notify.Observation {
	var fg string
	if m.mode == modePanes && m.panes != nil {
		fg = string(m.panes.sid)
	}
	out := make([]notify.Observation, 0, len(m.items))
	for _, it := range m.items {
		o := notify.Observation{ID: it.Session.ID, Name: m.label(it.Session), Why: it.Why, Status: bucketStatus(it.Bucket), CompletedPromptAt: it.Session.CompletedPromptAt}
		if o.Status == notify.StatusFinished && m.isOverseer(it.Session) {
			o.Status = notify.StatusOther // it ends a turn each time it is told something
		}
		if fg != "" {
			if sid, ok := m.ownedSession(it.Session); ok && string(sid) == fg {
				o.Foreground = true
			}
		}
		out = append(out, o)
	}
	return out
}

// isOverseer reports whether s is the overseer's row.
func (m *model) isOverseer(s fleet.Session) bool {
	sid, ok := m.ownedSession(s)
	if !ok {
		return false
	}
	for _, in := range m.sessions {
		if in.ID == sid {
			return len(in.Panes) > 0 && overseer.Is(in.Panes[0].Command)
		}
	}
	return false
}

// notifyHas reports whether the effective mode includes desktop
// notifications (desktop) or the bell (!desktop).
func notifyHas(c config.Config, desktop bool) bool {
	mode, _ := c.NotifyMode()
	return modeHas(mode, desktop)
}

func modeHas(mode string, desktop bool) bool {
	if desktop {
		return mode == config.NotifyDesktop || mode == config.NotifyBoth
	}
	return mode == config.NotifyBell || mode == config.NotifyBoth
}

// notifyFlip turns desktop notifications (desktop) or the bell (!desktop) on
// or off in the file's "notify", keeping the other half as it is.
func notifyFlip(c *config.Config, desktop bool) {
	// The file's value alone: $HV_NOTIFY is this shell's, not the file's.
	mode := config.DefaultNotify
	switch v := strings.ToLower(strings.TrimSpace(c.Notify)); v {
	case config.NotifyOff, config.NotifyBell, config.NotifyDesktop, config.NotifyBoth:
		mode = v
	}
	d, b := modeHas(mode, true), modeHas(mode, false)
	if desktop {
		d = !d
	} else {
		b = !b
	}
	switch {
	case d && b:
		c.Notify = config.NotifyBoth
	case d:
		c.Notify = config.NotifyDesktop
	case b:
		c.Notify = config.NotifyBell
	default:
		c.Notify = config.NotifyOff
	}
}

func bucketStatus(b rank.Bucket) notify.Status {
	switch b {
	case rank.BucketBlocked:
		return notify.StatusWaiting
	case rank.BucketDone:
		return notify.StatusFinished
	case rank.BucketWorking, rank.BucketAside:
		// Set aside is not waiting: no notification while it lasts, and one
		// when it ends with the agent still waiting (a snooze running out).
		return notify.StatusOther
	}
	return notify.StatusUnknown
}
