package roster

import (
	"context"
	"fmt"
	"time"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/fleet"
)

// RestoreBatch shares one lazy listing across a sequential CLI or Console
// restore. The zero value is ready for use. Pane restarts still use Bring.
type RestoreBatch struct {
	source fleet.Source
	jobs   map[string]string // conversation ID -> attachable job ID
	// claimed and continued keep two panes from reopening one conversation
	// (latest.go).
	claimed   map[string]string // conversation ID -> pane that resumes it by id
	continued map[string]string // agent and folder -> pane continuing its latest
}

// Bring returns a notice instead of starting a duplicate conversation.
func (b *RestoreBatch) Bring(ctx context.Context, e Entry, s Starter) (cmd []string, notice string, err error) {
	waitGone(ctx, e)
	plan, notice, err := b.check(ctx, e)
	if notice != "" || err != nil {
		return plan.Command, notice, err
	}
	cmd, err = startPlan(ctx, plan, s)
	return cmd, "", err
}

// check is e's resume plan, or a notice when the conversation it would
// continue is already running as a background session.
func (b *RestoreBatch) check(ctx context.Context, e Entry) (agents.Resume, string, error) {
	plan := Plan(e)
	if id := agents.ClaudeResumeTarget(plan.Command, e.Dir); id != "" {
		if b.jobs == nil {
			b.scan(ctx)
			// The latest transcript for --continue can change during the listing.
			id = agents.ClaudeResumeTarget(plan.Command, e.Dir)
		}
		if err := ctx.Err(); err != nil {
			return plan, "", err
		}
		if job := b.jobs[id]; job != "" {
			return agents.Resume{}, fmt.Sprintf("%s is running in the background (claude attach %s)", e.Name, job), nil
		}
	}
	return plan, "", nil
}

func (b *RestoreBatch) scan(ctx context.Context) {
	b.jobs = make(map[string]string)
	if b.source == nil {
		b.source = fleet.NewClaudeSource()
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// A malformed row need not invalidate other rows. If the listing is
	// unavailable, preserve the normal resume and fallback behaviour.
	sessions, _ := b.source.Scan(ctx)
	for _, s := range sessions {
		if s.Kind != fleet.KindBackground || !s.Attachable || s.SessionID == "" {
			continue
		}
		switch s.State {
		case fleet.StateIdle, fleet.StateWorking, fleet.StateNeedsInput:
			b.jobs[s.SessionID] = s.ID
		}
	}
}
