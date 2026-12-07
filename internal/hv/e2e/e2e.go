// Package e2e holds hv's whole-stack proofs: the tests no single lane can write
// because each one spans all of them.
//
// Everything below this package is unit-tested in its own package, against its
// own contract, with fakes where that is cheaper. None of that can observe the
// claims hv actually sells:
//
//   - a REAL coding agent, in a REAL PTY, rendered by the shipping emulator,
//     reached over a REAL local socket, with the multi-line paste gate holding
//     through the full stack rather than at the pane;
//   - a pane that OUTLIVES the client that was looking at it — the one
//     difference between hv and a terminal;
//   - several clients at different sizes, where the smallest viewport wins and
//     the session grows back when it leaves;
//   - one client wedged solid while the agent keeps running and the other
//     client keeps hearing about it.
//
// Each of those is a property of the composition. The emulator can bracket a
// paste correctly while the daemon handler hands it to the wrong method; the
// session manager can keep a pane alive while the server kills it with the
// connection; the fan-out can be correct for one subscriber and deadlock for
// two. So these tests are deliberately not mocked, and they assert on what a
// client can actually see: snapshots and events off the wire.
//
// # The wiring seam
//
// This package owns no implementation. It drives whatever [ManagerFactory] and
// [HandlerRegistrar] are set to — the real session.Manager and the real daemon
// verb handlers, wired in by cmd/hv's lane (see wiring.go, if present).
//
// Until both are set, the "wired" half of every test here SKIPS, naming exactly
// what is missing. It does not silently pass: a green run that proved nothing is
// worse than a red one, because it is indistinguishable from a working product.
//
// The other half of every test runs against a reference Manager and a reference
// set of handlers that live in this package's test files. Those are not a
// product: they exist so the harness itself, the assertions, and the contract
// the shipping lanes have to meet are all executable today, and so that the very
// same test bodies run unchanged against the real implementations the moment
// they are wired in. Where the reference implementation had to make a decision
// the session.Manager doc comment leaves open, it says so in a comment marked
// CONTRACT, and the shipping implementation has to make the same one.
package e2e

import (
	"errors"
	"strings"

	"github.com/Dukotah/hv/internal/hv/daemon"
	"github.com/Dukotah/hv/internal/hv/session"
)

// ManagerFactory builds the shipping [session.Manager] for the whole-stack
// tests. It is nil until a lane wires it in.
//
// The returned Manager must own real panes and a real layout: substituting a
// fake here would turn this package back into a unit test of itself.
var ManagerFactory func() (session.Manager, error)

// HandlerRegistrar registers the shipping daemon verb handlers against m. It is
// nil until a lane wires it in.
//
// It must register, at minimum, the verbs these tests exercise:
// session.create, session.list, session.kill, pane.create, pane.write,
// pane.resize, pane.close, attach, detach and snapshot.fetch. Use
// [daemon.Server.Replace] rather than Handle so that wiring twice in one process
// is not a panic.
var HandlerRegistrar func(*daemon.Server, session.Manager) error

// Wired reports whether the shipping implementation is available, and when it is
// not, exactly what is missing. The string is what the skipped tests print, so it
// is written for whoever is reading a test log, not for a logger.
func Wired() (bool, string) {
	var missing []string
	if ManagerFactory == nil {
		missing = append(missing, "e2e.ManagerFactory (the shipping session.Manager constructor)")
	}
	if HandlerRegistrar == nil {
		missing = append(missing, "e2e.HandlerRegistrar (the shipping daemon verb handlers)")
	}
	if len(missing) == 0 {
		return true, ""
	}
	return false, "not wired yet: " + strings.Join(missing, " and ") +
		" is nil. Set it in internal/hv/e2e/wiring.go once the lane lands; " +
		"until then the whole-stack claim is UNPROVEN for the shipping code."
}

// errNilWiring is what the registrar in wiring.go returns when it is handed a
// nil server or Manager, which is a programming error in the harness rather
// than a product failure.
var errNilWiring = errors.New("e2e: nil server or Manager handed to the handler registrar")
