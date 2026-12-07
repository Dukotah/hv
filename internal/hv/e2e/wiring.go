package e2e

import (
	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/session"
)

// This file is the whole seam. It names the shipping implementation in exactly
// two places so that the whole-stack tests run against what hv actually ships
// rather than against anything this package wrote.
//
// If a lane renames either symbol, this file is the only thing that has to
// change — and if it is deleted, every "wired" subtest skips with the reason
// from [Wired] instead of silently passing.
func init() {
	ManagerFactory = func() (session.Manager, error) { return session.New(), nil }
	HandlerRegistrar = func(s *daemon.Server, m session.Manager) error {
		// RegisterManagerHandlers returns nothing and ignores a nil pair, so the
		// one failure mode worth converting into an error here is being handed
		// one.
		if s == nil || m == nil {
			return errNilWiring
		}
		daemon.RegisterManagerHandlers(s, m)
		return nil
	}
}
