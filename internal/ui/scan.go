package ui

import (
	"context"
	"fmt"
	"time"

	"github.com/Dukotah/hv/internal/fleet"
	"github.com/Dukotah/hv/internal/rank"
	"github.com/Dukotah/hv/internal/session"
	"github.com/Dukotah/hv/internal/usage"
)

// scanTimeout bounds one poll. A source that hangs must not freeze the console,
// so the context expires well inside the poll interval and whatever came back in
// time is used.
const scanTimeout = 1500 * time.Millisecond

// scanResult is one poll's outcome. Items may be non-empty AND err non-nil: a
// partial fleet with a complaint in the status bar beats a blank screen (fleet's
// Source contract requires sources to behave the same way).
type scanResult struct {
	At    time.Time
	Items []rank.Item
	Count map[rank.Bucket]int
	Err   error
	Usage map[string]usage.Report // by session id; nil when not read
}

// scanOnce walks every source, merges by ID, and ranks.
//
// The fold is fleet.Merge, not a local copy: fleet documents the precedence rules
// (later wins on State, emptiness never wins, a known Kind is never overwritten,
// Attachable only goes false->true, and a next session with no ID is reconciled
// onto a prior one by PID so one session never shows up twice). Re-implementing
// any of that here is how the Console would quietly take Attach away from a
// background session that a process scan guessed was interactive.
//
// The recover is a goroutine guard, not error handling: this runs inside a
// tea.Cmd goroutine, where an escaping panic kills the program and leaves the
// terminal in raw mode. It converts that into a status-bar error instead.
// annotator adds cross-cutting facts to a merged fleet. The only one in Phase 1
// is fleet.Tmux, which maps a PID to its "session:window.pane" so that `enter` on
// an interactive session can jump to it.
//
// It is an interface, and a parameter rather than a global, for one reason: the
// real one shells out to `tmux list-panes` and walks /proc, and a unit test must
// be able to pass nil and get a scan that touches no process at all.
type annotator interface {
	Annotate(ctx context.Context, sessions []fleet.Session) ([]fleet.Session, error)
}

// defaultAnnotator is what the console runs with. Constructed per scan because
// fleet.Tmux holds no state worth keeping between polls.
func defaultAnnotator() annotator { return &fleet.Tmux{} }

func scanOnce(ctx context.Context, sources []fleet.Source, now time.Time, ann annotator) scanResult {
	return scanWith(ctx, sources, now, ann, nil, nil)
}

// scanWith is scanOnce with the Console's memory between polls: tr stamps
// each session's LastChange on a state transition (see rank.Tracker), which
// is what orders "waiting on you" by who has waited longest. A nil tr ranks
// on whatever times the sources reported, as a one-shot scan must.
//
// mgr, when it is a daemon-backed Manager, also brings the daemon's memory:
// when each pane it runs entered its state (heldStates), which is what a
// Console that has just opened cannot know for itself. nil, or a Manager that
// knows nothing (an in-process one, an older daemon), leaves the Tracker to
// start its clocks when it first sees each session, as before.
func scanWith(ctx context.Context, sources []fleet.Source, now time.Time, ann annotator, tr *rank.Tracker, mgr session.Manager) (res scanResult) {
	res.At = now
	defer func() {
		if r := recover(); r != nil {
			res.Err = fmt.Errorf("scan panicked: %v", r)
			if res.Count == nil {
				res.Count = map[rank.Bucket]int{}
			}
		}
	}()

	var (
		merged []fleet.Session
		errs   []error
	)
	for _, src := range sources {
		sessions, err := scanSource(ctx, src)
		if err != nil {
			errs = append(errs, err)
		}
		merged = fleet.Merge(merged, sessions)
	}
	// After the merge, never inside it: see fleet.QualifyPIDs.
	merged = fleet.QualifyPIDs(merged)

	// tmux targets are what make `enter` on an interactive session do anything,
	// and nothing else in the chain can supply them: a Source reports the session
	// it found, not which pane happens to contain it. Without this the console
	// renders every interactive session as "term" and answers enter with
	// "not in tmux", while `hv -once` — which does annotate — says otherwise.
	//
	// A tmux failure is NOT a scan error. tmux is optional (no server, or not
	// installed at all), the fleet is complete without it, and putting
	// "tmux: executable file not found" in the status bar every 2s would bury
	// the errors that do matter. The targets are simply absent.
	if ann != nil {
		actx, cancel := context.WithTimeout(ctx, scanTimeout)
		annotated, err := ann.Annotate(actx, merged)
		cancel()
		if err == nil {
			merged = annotated
		}
	}

	// Before Stamp, which takes it as the source's own time on first sight.
	merged = rank.Recall(merged, heldStates(ctx, mgr))
	// After QualifyPIDs, so the clock is keyed by the identity the Console
	// pins and a reused pid starts a clock of its own.
	merged = tr.Stamp(merged, now)
	res.Items = rank.Inbox(merged, now)
	res.Count = rank.Counts(res.Items)
	if res.Count == nil {
		res.Count = map[rank.Bucket]int{}
	}
	res.Err = joinErrs(errs)
	return res
}

// heldStates is what hv's daemon holds about the panes it runs: the state it
// last read for each and when the pane entered it, keyed by the pane's process
// id, which is how a fleet session found in the process table is matched to
// its pane (paneScreen in cmd/hv matches the same way). A Manager that fails,
// or knows nothing, gives nothing: the Console then dates each session from
// when it first sees it.
func heldStates(ctx context.Context, mgr session.Manager) map[int]rank.Held {
	if mgr == nil {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	list, err := mgr.List(lctx)
	if err != nil {
		return nil
	}
	var out map[int]rank.Held
	for _, in := range list {
		for _, p := range in.Panes {
			if p.Pid <= 0 || p.Exited || p.HeldSince.IsZero() {
				continue
			}
			if out == nil {
				out = map[int]rank.Held{}
			}
			out[p.Pid] = rank.Held{State: p.HeldState, Since: p.HeldSince}
		}
	}
	return out
}

// scanSource isolates one source: its panic or error is attributed to it by name
// and does not stop the other sources from being asked. Sources shell out and
// read /proc, so a panic in one is a real possibility and may not cost the user
// the other sources' sessions.
func scanSource(ctx context.Context, src fleet.Source) (sessions []fleet.Session, err error) {
	name := "source"
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s panicked: %v", name, r)
		}
	}()
	if n := src.Name(); n != "" {
		name = n
	}
	cctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	sessions, err = src.Scan(cctx)
	if err != nil {
		err = fmt.Errorf("%s: %w", name, err)
	}
	return sessions, err
}

func joinErrs(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	msg := errs[0].Error()
	return fmt.Errorf("%s (+%d more)", msg, len(errs)-1)
}
