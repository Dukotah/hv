package ui

import (
	"context"

	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/session"
)

// mgrStarter is roster.Starter over a session Manager: how the Console's R
// starts a lost agent, and replaces it with a fresh start if continuing its
// conversation failed at once.
type mgrStarter struct {
	mgr session.Manager
	e   roster.Entry
	// cols and rows are for an entry that does not know its own size.
	cols, rows int
	id         session.ID
}

func (s *mgrStarter) Start(ctx context.Context, cmd []string) error {
	cols, rows := s.e.Size(s.cols, s.rows)
	info, err := s.mgr.Create(ctx, session.CreateSpec{
		Name: s.e.Name, Origin: s.e.Origin, Cols: cols, Rows: rows,
		First: &session.PaneSpec{Command: cmd, Dir: s.e.Dir},
	})
	s.id = info.ID
	return err
}

func (s *mgrStarter) Exited(ctx context.Context) (bool, error) {
	in, err := s.mgr.Get(ctx, s.id)
	if err != nil {
		// Gone: the Manager reaped it.
		return true, nil
	}
	for _, p := range in.Panes {
		if !p.Exited {
			return false, nil
		}
	}
	return true, nil
}

func (s *mgrStarter) Discard(ctx context.Context) error {
	if s.id == "" {
		return nil
	}
	if _, err := s.mgr.Get(ctx, s.id); err != nil {
		return nil
	}
	return s.mgr.Kill(ctx, s.id)
}
