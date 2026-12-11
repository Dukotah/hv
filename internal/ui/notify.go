package ui

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/notify"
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
}

// notifyScan runs after each poll: it compares the fleet with the last one and
// returns the command that delivers whatever deserves a notification.
func (m *model) notifyScan(at time.Time) tea.Cmd {
	n := &m.notifier
	mode, _ := m.cfg.NotifyMode()
	var ns []notify.Notification
	n.mem, ns = notify.Decide(n.mem, m.notifyObservations(), at, notify.Policy{Finished: m.cfg.NotifiesFinished()})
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
		cmds = append(cmds, func() tea.Msg {
			for _, x := range ns {
				_ = send(context.Background(), x)
			}
			return nil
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
		o := notify.Observation{ID: it.Session.ID, Name: m.label(it.Session), Why: it.Why, Status: bucketStatus(it.Bucket)}
		if fg != "" {
			if sid, ok := m.ownedSession(it.Session); ok && string(sid) == fg {
				o.Foreground = true
			}
		}
		out = append(out, o)
	}
	return out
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
	case rank.BucketWorking:
		return notify.StatusOther
	}
	return notify.StatusUnknown
}
