package roster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/session"
)

// Bringing back a whole session: every pane, in the layout it had.
//
// Each pane is planned as a one-pane entry always was (its own conversation
// by id where the roster knows it, waiting for its old process, the background
// check, the fresh-start fallback), and session.Build puts the panes back in
// their tree. A pane that cannot come back is reported by name with the
// reason, and its siblings still come back (#68, #72).

// Outcome is what happened to one pane.
type Outcome int

// Outcomes.
const (
	// Back: the pane is running again.
	Back Outcome = iota
	// Failed: starting it went wrong. Err says how.
	Failed
	// Background: its conversation is running as a background session, so a
	// second copy was not started. Notice says how to reach it.
	Background
	// Gone: its folder no longer exists, so there is nothing to start it in.
	Gone
	// Fresh: the pane is running again, but in a new conversation, because
	// the one it would have continued could not be told apart from another
	// pane's (latest.go). Notice says why. It counts as back, not as failed.
	Fresh
)

// PaneResult is one pane of a restored session.
type PaneResult struct {
	// Label names the pane to a person: the session's name, and for a split
	// session which pane and folder.
	Label   string
	Dir     string
	Outcome Outcome
	// Command is what the pane runs, when it is Back.
	Command []string
	Err     error
	Notice  string
}

// SessionResult is what restoring one entry did.
type SessionResult struct {
	Name  string
	Panes []PaneResult
	// Layout is set when the panes are back but the layout is not exactly as
	// it was (a ratio, the focus or the zoom).
	Layout error
}

// Count is how many of the session's panes had outcome o.
func (r SessionResult) Count(o Outcome) int {
	n := 0
	for _, p := range r.Panes {
		if p.Outcome == o {
			n++
		}
	}
	return n
}

// Partial is the "alpha: 1 of 2 panes back" line for a split session that did
// not come back whole ("alpha: 1 of 2 panes back, 1 started fresh" when some
// came back in a new conversation), or "" when it did or had one pane.
func (r SessionResult) Partial() string {
	if len(r.Panes) < 2 || r.Count(Back) == len(r.Panes) {
		return ""
	}
	line := fmt.Sprintf("%s: %d of %d panes back", r.Name, r.Count(Back), len(r.Panes))
	if n := r.Count(Fresh); n > 0 {
		line += fmt.Sprintf(", %d started fresh", n)
	}
	return line
}

var errNotStarted = errors.New("was not started")

// skipped is a plan's refusal to start a pane, which session.Build records as
// a notice rather than a failure.
type skipped string

func (s skipped) Error() string        { return string(s) }
func (s skipped) Is(target error) bool { return target == session.ErrSkipped }

// BringSession starts every pane of a lost session in m, in the layout it had.
// cols and rows are the size for an entry that does not know its own.
func (b *RestoreBatch) BringSession(ctx context.Context, e Entry, m session.Manager, cols, rows int) SessionResult {
	panes := e.PaneList()
	res := SessionResult{Name: e.Name, Panes: make([]PaneResult, len(panes))}
	index := map[layout.ID]int{}
	for i, p := range panes {
		label := paneLabel(e.Name, i, len(panes), p.Dir)
		res.Panes[i] = PaneResult{Label: label, Dir: p.Dir, Outcome: Failed, Err: errNotStarted}
		index[p.ID] = i
	}
	plan := func(ctx context.Context, leaf layout.ID) (session.LeafStart, error) {
		i, ok := index[leaf]
		if !ok {
			return session.LeafStart{}, fmt.Errorf("the layout names pane %q, which the roster does not have", leaf)
		}
		p, r := panes[i], &res.Panes[i]
		if st, err := os.Stat(p.Dir); err != nil || !st.IsDir() {
			r.Outcome, r.Err = Gone, nil
			return session.LeafStart{}, skipped(fmt.Sprintf("%s skipped: %s is gone", r.Label, p.Dir))
		}
		pe := paneEntry(p, r.Label)
		waitGone(ctx, pe)
		resume, notice, err := b.check(ctx, pe)
		if err != nil {
			return session.LeafStart{}, err
		}
		if notice != "" {
			r.Outcome, r.Err, r.Notice = Background, nil, notice
			return session.LeafStart{}, skipped(notice)
		}
		if why := b.shareLatest(r.Label, p.Dir, resume.Command); why != "" {
			fresh, ok := agents.FreshCommand(resume.Command)
			if !ok {
				return session.LeafStart{}, fmt.Errorf("not started: %s, and hv cannot start %q fresh", why, strings.Join(resume.Command, " "))
			}
			r.Outcome, r.Notice = Fresh, why
			return session.LeafStart{Pane: session.PaneSpec{Command: fresh, Dir: p.Dir}}, nil
		}
		return session.LeafStart{Pane: session.PaneSpec{Command: resume.Command, Dir: p.Dir}, Fallback: resume.Fallback}, nil
	}
	c, rr := e.Size(cols, rows)
	built, _ := session.Build(ctx, m, session.BuildSpec{Name: e.Name, Origin: e.Origin, Cols: c, Rows: rr, Tree: e.Tree()}, plan, FallbackGrace)
	for _, l := range built.Leaves {
		i, ok := index[l.Leaf]
		if !ok {
			continue
		}
		r := &res.Panes[i]
		switch {
		case l.Started():
			if r.Outcome != Fresh {
				r.Outcome = Back
			}
			r.Command = l.Command
		case l.Err != nil:
			r.Outcome, r.Err, r.Notice = Failed, l.Err, ""
		case r.Outcome == Fresh:
			r.Outcome, r.Notice = Failed, ""
		}
		// Otherwise: Gone or Background, which plan set, or never tried.
	}
	res.Layout = built.Layout
	return res
}

// String is a one-line account of one pane, for `hv restore`.
func (p PaneResult) String() string {
	switch p.Outcome {
	case Back:
		return fmt.Sprintf("back  (%s)", strings.Join(p.Command, " "))
	case Failed:
		return fmt.Sprintf("FAILED: %v", p.Err)
	case Gone:
		return fmt.Sprintf("skipped: %s is gone", p.Dir)
	case Fresh:
		return fmt.Sprintf("started fresh  (%s): %s", strings.Join(p.Command, " "), p.Notice)
	default:
		return p.Notice
	}
}
