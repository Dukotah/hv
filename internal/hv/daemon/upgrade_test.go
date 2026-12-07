package daemon

// Portable upgrade tests: what a client is TOLD when an upgrade cannot happen.
// The degradation is part of the deliverable, so it is tested like one.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/hv/session"
)

// upgradeTestServer brings up a manager server with a chosen Upgrader.
func upgradeTestServer(t *testing.T, mgr session.Manager, up Upgrader) Endpoint {
	t.Helper()
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{
		Transport:        DefaultTransport(),
		Endpoint:         ep,
		Logger:           quietLogger(),
		Version:          "test",
		HandshakeTimeout: 2 * time.Second,
		Manager:          mgr,
		Upgrader:         up,
	})
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
	})
	return ep
}

// TestAnUpgradeThisPlatformCannotDoIsRefusedWithItsReason.
//
// This is the Windows path, tested everywhere. The failure mode it exists to
// prevent is the one that costs a user their work: an `hv upgrade` that appears
// to succeed on a platform that cannot do it. Either silently doing nothing or
// silently restarting would be worse than refusing, so the verb refuses — and
// it refuses with the SPECIFIC reason, because "unimplemented" tells a user
// nothing about whether their agents are safe or what to do instead.
func TestAnUpgradeThisPlatformCannotDoIsRefusedWithItsReason(t *testing.T) {
	mgr := newFakeManager()
	const reason = "no execve here: a ConPTY is owned by the process that created it"
	ep := upgradeTestServer(t, mgr, unsupportedUpgrader{reason: reason})
	c := dialTest(t, ep)

	_, err := c.Upgrade(context.Background(), "test")
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("Upgrade err = %v, want a protocol error", err)
	}
	if pe.Code != CodeUnimplemented {
		t.Fatalf("code = %s, want %s: nothing is broken, the platform simply cannot do it", pe.Code, CodeUnimplemented)
	}
	if pe.Message != reason {
		t.Fatalf("message = %q, want the platform's own reason %q", pe.Message, reason)
	}
}

// TestADaemonWithNoUpgraderSaysSoRatherThanAppearingToWork: the verb is wired
// unconditionally (so no client ever sees "unknown verb" and retries), which
// means a daemon built without an upgrader has to answer for itself.
func TestADaemonWithNoUpgraderSaysSoRatherThanAppearingToWork(t *testing.T) {
	mgr := newFakeManager()
	ep := upgradeTestServer(t, mgr, nil)
	c := dialTest(t, ep)

	_, err := c.Upgrade(context.Background(), "test")
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeUnimplemented {
		t.Fatalf("Upgrade err = %v, want %s", err, CodeUnimplemented)
	}
	if !strings.Contains(pe.Message, "restart it by hand") {
		t.Fatalf("message = %q, want it to say what to do instead", pe.Message)
	}
}

// TestUpgradeIsAcceptedBeforeItHappens.
//
// Success is unreportable: on a successful upgrade the process image that owes
// the client an answer no longer exists. So the verb answers "accepted" first
// and acts afterwards, and the response carries the pid — which is the value a
// client compares after reconnecting, because an in-place exec keeps it.
func TestUpgradeIsAcceptedBeforeItHappens(t *testing.T) {
	mgr := newFakeManager()
	fired := make(chan struct{}, 1)
	ep := upgradeTestServer(t, mgr, &recordingUpgrader{fired: fired})
	c := dialTest(t, ep)

	resp, err := c.Upgrade(context.Background(), "because")
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !resp.Accepted {
		t.Fatal("Accepted = false")
	}
	if resp.PID != serverPID() {
		t.Fatalf("PID = %d, want this process %d", resp.PID, serverPID())
	}
	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon answered but never attempted the upgrade")
	}
}

// TestUpgradeIsNotShutdown is a guard against the worst possible refactor.
//
// Both verbs end the daemon's current process image; only one of them ends the
// user's agents. If they were ever collapsed into one verb with a flag, the
// difference would be a typo away, and the cost of the typo is a fleet.
func TestUpgradeIsNotShutdown(t *testing.T) {
	t.Parallel()
	if VerbDaemonUpgrade == VerbShutdown {
		t.Fatal("the upgrade and shutdown verbs are the same string")
	}
	if !KnownVerb(VerbDaemonUpgrade) {
		t.Fatal("the upgrade verb is not in the table, so Handle would panic on it")
	}
	spec, ok := Verbs[VerbDaemonUpgrade]
	if !ok || spec.NewRequest == nil || spec.NewResponse == nil {
		t.Fatal("the upgrade verb has no payload constructors")
	}
}

type recordingUpgrader struct{ fired chan struct{} }

func (u *recordingUpgrader) Supported() (bool, string) { return true, "" }

func (u *recordingUpgrader) Upgrade(context.Context) error {
	select {
	case u.fired <- struct{}{}:
	default:
	}
	return errors.New("not really upgrading in a test")
}
