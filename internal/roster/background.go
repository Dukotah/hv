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
}

// Bring returns a notice instead of starting a duplicate conversation.
func (b *RestoreBatch) Bring(ctx context.Context, e Entry, s Starter) (cmd []string, notice string, err error) {
	waitGone(ctx, e)
	plan := Plan(e)
	if id := agents.ClaudeResumeTarget(plan.Command, e.Dir); id != "" {
		if b.jobs == nil {
			b.scan(ctx)
			// The latest transcript for --continue can change during the listing.
			id = agents.ClaudeResumeTarget(plan.Command, e.Dir)
		}
		if err := ctx.Err(); err != nil {
			return plan.Command, "", err
		}
		if job := b.jobs[id]; job != "" {
			return nil, fmt.Sprintf("%s is running in the background (claude attach %s)", e.Name, job), nil
		}
	}
	cmd, err = startPlan(ctx, plan, s)
	return cmd, "", err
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
