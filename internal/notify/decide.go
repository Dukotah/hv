// Package notify tells a person that an agent has started waiting on them.
//
// It has two halves. [Decide] is the policy, a pure function: given what was
// seen last time and what is seen now, which sessions deserve a notification.
// [Send] and [Bell] are the delivery: a desktop notification through whatever
// the platform already has (a WinRT toast through Windows PowerShell, also
// from inside WSL; notify-send; osascript), and the terminal bell. No new
// dependency, no daemon of its own.
//
// The policy is deliberately quiet, because a notification that fires when
// nothing needs you trains you to ignore the next one:
//
//   - Only a TRANSITION notifies: into "waiting on you", and (optionally)
//     from working into "finished". A session already waiting when the
//     watcher starts was not just now waiting — it was there when you last
//     looked, or before hv ran.
//   - A session notifies at most once per rate-limit window, however much it
//     flaps between waiting and working.
//   - The session in the foreground — the one you are looking at — never
//     notifies.
//   - An unknown reading is not a transition: a screen nobody could classify
//     says nothing about whether the agent moved.
package notify

import (
	"sort"
	"time"
)

// Status is the part of an agent's state notifications care about.
type Status int

const (
	// StatusOther is working, or anything that is neither waiting nor finished.
	StatusOther Status = iota
	// StatusWaiting is blocked on a human: a question, an approval, a limit.
	StatusWaiting
	// StatusFinished is done with its turn (or its process ended).
	StatusFinished
	// StatusUnknown is a reading that could not be made.
	StatusUnknown
)

// Observation is one session as seen by one poll.
type Observation struct {
	ID   string
	Name string
	// Why is the reading's explanation, used as the notification's body.
	Why    string
	Status Status
	// Foreground: the user is looking at this session right now.
	Foreground bool
	// CompletedPromptAt is the prompt time of a hook-confirmed completed turn.
	CompletedPromptAt time.Time
}

// Policy tunes [Decide].
type Policy struct {
	// Window is the per-session rate limit: after a notification, the same
	// session stays silent this long. Zero means [DefaultWindow].
	Window time.Duration
	// Finished also notifies on observed or hook-confirmed turn completion.
	Finished bool
	// PollStartedAt is when the watcher began gathering this poll. Zero means now.
	PollStartedAt time.Time
}

// DefaultWindow is long enough that an agent flapping between a prompt and
// work notifies once per bout, short enough that the next real question an
// hour later is not swallowed.
const DefaultWindow = 2 * time.Minute

// forgetAfter drops a session not seen for this long, so a long-running
// watcher's memory does not grow with every agent that ever ran.
const forgetAfter = 10 * time.Minute

// Notification is one thing to tell the user.
type Notification struct {
	ID, Name, Why string
	// Status is what the session became: StatusWaiting or StatusFinished.
	Status Status
}

// Title is the notification's heading: "<name> is waiting on you" or
// "<name> finished".
func (n Notification) Title() string {
	name := n.Name
	if name == "" {
		name = n.ID
	}
	if n.Status == StatusFinished {
		return name + " finished"
	}
	return name + " is waiting on you"
}

// Memory is what [Decide] carries from one poll to the next. The zero value
// is a watcher that has seen nothing yet.
type Memory struct {
	started bool
	seen    map[string]seenEntry
}

type seenEntry struct {
	status   Status
	lastSeen time.Time
	fired    time.Time // zero: never notified

	promptCutoff time.Time // prompts through this time have been accounted for
}

// Decide compares a poll with the last one and returns the new memory and the
// notifications to send, in ID order. It never modifies mem.
func Decide(mem Memory, obs []Observation, now time.Time, p Policy) (Memory, []Notification) {
	window := p.Window
	if window <= 0 {
		window = DefaultWindow
	}
	started := p.PollStartedAt
	if started.IsZero() || started.After(now) {
		started = now
	}
	next := Memory{started: true, seen: make(map[string]seenEntry, len(mem.seen)+len(obs))}
	for id, e := range mem.seen {
		if now.Sub(e.lastSeen) <= forgetAfter {
			next.seen[id] = e
		}
	}

	var out []Notification
	for _, o := range obs {
		prev, known := next.seen[o.ID]
		e := prev
		e.lastSeen = now
		// Reading the panes can take time after the hook snapshot. A prompt
		// during that gap belongs to the next poll unless we already saw it.
		if started.After(e.promptCutoff) {
			e.promptCutoff = started
		}
		if o.CompletedPromptAt.After(e.promptCutoff) && !o.CompletedPromptAt.After(now) {
			e.promptCutoff = o.CompletedPromptAt
		}
		if o.Status == StatusUnknown {
			// Keep the last real reading. A new session read as unknown is
			// remembered as unknown: its first real reading can still be news
			// if it is waiting, but it has not been seen working, so an idle
			// reading next is not "finished" (an agent hv just brought back,
			// which reads unknown while it starts, used to toast "finished").
			if !known {
				e.status = StatusUnknown
			}
			next.seen[o.ID] = e
			continue
		}
		e.status = o.Status

		// Before the first poll there is nothing to compare with: whatever
		// is waiting now was waiting before hv looked.
		// A prompt followed by Stop can fit between two idle readings.
		// Compare with the previous cutoff so even a muted turn is consumed.
		short := o.CompletedPromptAt.After(prev.promptCutoff) && !o.CompletedPromptAt.After(now)
		fire := mem.started && ((o.Status == StatusWaiting && o.Status != prev.status) ||
			(p.Finished && o.Status == StatusFinished && known && (prev.status == StatusOther || short)))
		// A session that appears after the first poll was not "already
		// waiting": it is new, and new work that needs you is news. A session
		// that appears idle has finished nothing — it was just started, or
		// restored, or found — so require work or a confirmed turn: `hv
		// restore` once put up a "finished" toast for every agent it brought
		// back.
		if fire && o.Foreground {
			fire = false
		}
		if fire && !prev.fired.IsZero() && now.Sub(prev.fired) < window {
			fire = false
		}
		if fire {
			e.fired = now
			out = append(out, Notification{ID: o.ID, Name: o.Name, Why: o.Why, Status: o.Status})
		}
		next.seen[o.ID] = e
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return next, out
}
