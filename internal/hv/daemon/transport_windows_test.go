//go:build windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

// These are the RUNTIME tests for the named-pipe transport. They are behind
// `//go:build windows` because they call Win32 directly, which means they do
// not compile — let alone run — on the Linux/WSL box most of hv is developed
// on. They are not dead weight: `GOOS=windows go vet ./internal/hv/daemon/...`
// type-checks them on every platform, and they execute the first time anyone
// runs `go test` on real Windows. transport_windows_stub_test.go says the same
// thing out loud to whoever is reading test output on Linux.
//
// Nothing here touches the user's real endpoint: every test makes its own
// uniquely-named pipe. There is no shared namespace to pollute and no file to
// leave behind, since a pipe dies with the process that created it.

// serveEcho accepts until the listener closes, echoing bytes. Several tests need
// *something* behind the pipe, because the single-instance probe only reports
// ErrAlreadyRunning when a connection actually completes.
func serveEcho(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_, _ = io.Copy(c, c)
		}()
	}
}

func TestWindowsTransportNameAndEndpoint(t *testing.T) {
	if got := DefaultTransport().Name(); got != "npipe" {
		t.Fatalf("transport name = %q, want npipe", got)
	}
	ep, err := DefaultEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ep.Addr, PipePrefix+"hv-") {
		t.Fatalf("endpoint = %q, want a %shv- prefix", ep.Addr, PipePrefix)
	}
	if err := validatePipeName(ep.Addr); err != nil {
		t.Fatalf("DefaultEndpoint produced an invalid pipe name: %v", err)
	}
	// The endpoint is per-account, like the Unix socket is per-uid: the SID
	// must actually be in the name.
	sid, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ep.Addr, sanitizePipeID(sid)) {
		t.Fatalf("endpoint %q does not contain this account's SID %q", ep.Addr, sid)
	}
	// DefaultEndpoint must be idempotent — it creates nothing, unlike Unix.
	ep2, err := DefaultEndpoint()
	if err != nil || ep2 != ep {
		t.Fatalf("DefaultEndpoint() = %v, %v on the second call; want %v", ep2, err, ep)
	}
}

// TestWindowsPipeDACLIsWhatWeIntended is the security-parity test: it reads the
// descriptor back off a LIVE pipe and checks it against the policy
// controlPipeSDDL promises. The assertion itself is shared with
// TestControlEndpointIsPrivate (testendpoint_windows_test.go) so that the
// transport and the full server are held to one standard.
func TestWindowsPipeDACLIsWhatWeIntended(t *testing.T) {
	ep := testEndpoint(t)
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// An accept has to be PENDING for the descriptor to be readable by name.
	// go-winio posts a ConnectNamedPipe only when Accept is called, and an open
	// against a pipe with no instance in a listening state fails with
	// ERROR_PIPE_BUSY forever — no retry can help. A bare Listen is therefore
	// not the state the daemon is ever actually in, and testing it was testing
	// a configuration that does not ship. The DACL assertion itself is
	// unchanged: it is still read back off the live object.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	assertEndpointIsPrivate(t, ep)
}

// TestWindowsListenRefusesWithoutADescriptor proves there is no insecure
// fallback: an unparseable descriptor fails the listen instead of letting
// go-winio install its permissive default ACL.
func TestWindowsListenRefusesWithoutADescriptor(t *testing.T) {
	tr := windowsTransport{sddl: "this is not SDDL"}
	ln, err := tr.Listen(context.Background(), testEndpoint(t))
	if err == nil {
		_ = ln.Close()
		t.Fatal("a bad security descriptor must refuse the listen, not fall back to the default ACL")
	}
}

// TestWindowsStalePipeVanishesWithItsOwner is the counterpart of the Unix
// stale-socket takeover test. There is no corpse to reclaim: closing the last
// server handle destroys the pipe object, so the next Listen simply succeeds.
func TestWindowsStalePipeVanishesWithItsOwner(t *testing.T) {
	ep := testEndpoint(t)
	tr := DefaultTransport()
	ln, err := tr.Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Dial(context.Background(), ep); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("after close, dial err = %v, want ErrNotRunning", err)
	}
	ln2, err := tr.Listen(context.Background(), ep)
	if err != nil {
		t.Fatalf("the name was not reclaimable after the owner closed it: %v", err)
	}
	defer ln2.Close()
	go serveEcho(ln2)
	conn, err := tr.Dial(context.Background(), ep)
	if err != nil {
		t.Fatalf("dial after takeover: %v", err)
	}
	_ = conn.Close()
}

func TestWindowsLivePipeIsNotStolen(t *testing.T) {
	ep := testEndpoint(t)
	tr := DefaultTransport()
	ln, err := tr.Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveEcho(ln)
	time.Sleep(20 * time.Millisecond)

	if _, err := tr.Listen(context.Background(), ep); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("err = %v, want ErrAlreadyRunning", err)
	}
}

func TestWindowsDialNothingIsErrNotRunning(t *testing.T) {
	ep := testEndpoint(t)
	if _, err := DefaultTransport().Dial(context.Background(), ep); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v, want ErrNotRunning", err)
	}
}

func TestWindowsEmptyAndInvalidEndpointsAreRejected(t *testing.T) {
	tr := DefaultTransport()
	if _, err := tr.Listen(context.Background(), Endpoint{}); err == nil {
		t.Error("Listen accepted an empty endpoint")
	}
	if _, err := tr.Dial(context.Background(), Endpoint{}); err == nil {
		t.Error("Dial accepted an empty endpoint")
	}
	for _, bad := range []string{`C:\temp\hv.sock`, `\\host\pipe\hv`, PipePrefix, PipePrefix + `sub\hv`} {
		if _, err := tr.Listen(context.Background(), Endpoint{Addr: bad}); err == nil {
			t.Errorf("Listen accepted %q", bad)
		}
		if _, err := tr.Dial(context.Background(), Endpoint{Addr: bad}); err == nil {
			t.Errorf("Dial accepted %q", bad)
		}
	}
}

// TestWindowsDialHonoursAContextThatIsAlreadyDone guards the one place a
// context could be ignored: go-winio's busy-retry loop.
func TestWindowsDialHonoursAContextThatIsAlreadyDone(t *testing.T) {
	ep := testEndpoint(t)
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveEcho(ln)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := DefaultTransport().Dial(ctx, ep); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// TestWindowsConcurrentClients is the parity check for the acceptance criterion
// "two concurrent clients attached to one session both receive the same event
// sequence; neither can starve the other" — at the transport layer that means
// many simultaneous pipe instances, which is the thing a hand-rolled
// CreateNamedPipeW would most likely get wrong.
func TestWindowsConcurrentClients(t *testing.T) {
	ep := testEndpoint(t)
	tr := DefaultTransport()
	ln, err := tr.Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveEcho(ln)

	const n = 8
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := tr.Dial(ctx, ep)
			if err != nil {
				errCh <- fmt.Errorf("client %d dial: %w", i, err)
				return
			}
			defer conn.Close()
			msg := fmt.Sprintf("hello-%d", i)
			if _, err := conn.Write([]byte(msg)); err != nil {
				errCh <- fmt.Errorf("client %d write: %w", i, err)
				return
			}
			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(conn, buf); err != nil {
				errCh <- fmt.Errorf("client %d read: %w", i, err)
				return
			}
			if string(buf) != msg {
				errCh <- fmt.Errorf("client %d got %q, want %q", i, buf, msg)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// TestWindowsCloseUnblocksAccept is what server.go's accept loop depends on:
// it treats net.ErrClosed as a clean stop, and go-winio's
// ErrPipeListenerClosed is defined as net.ErrClosed. If that ever changes
// upstream, a graceful shutdown would start returning an error instead of nil,
// and this test is how we would find out.
func TestWindowsCloseUnblocksAccept(t *testing.T) {
	ln, err := DefaultTransport().Listen(context.Background(), testEndpoint(t))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after Close returned %v, want net.ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not unblock Accept")
	}
}

// TestWindowsServerRoundTripOverAPipe drives the real server and client over
// the named pipe, so the transport is proven against the actual protocol rather
// than only against echo bytes. Graceful shutdown is included: the pipe has no
// filesystem entry, so removeEndpoint is a no-op and the only thing that frees
// the name is the listener closing.
func TestWindowsServerRoundTripOverAPipe(t *testing.T) {
	ep := testEndpoint(t)
	srv := NewServer(ServerOptions{Endpoint: ep, Version: "test"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Listen(ctx); err != nil {
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()

	cl, err := Dial(ctx, ClientOptions{Endpoint: ep})
	if err != nil {
		t.Fatalf("client dial over named pipe: %v", err)
	}
	if _, err := cl.Ping(ctx); err != nil {
		t.Fatalf("ping over named pipe: %v", err)
	}
	if err := cl.Close(); err != nil {
		t.Errorf("client close: %v", err)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Errorf("shutdown: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Errorf("Serve returned %v, want nil on a graceful stop", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Serve did not return after Shutdown")
	}
	// The name must be free again immediately.
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatalf("the pipe name was not released by shutdown: %v", err)
	}
	_ = ln.Close()
}

// TestWindowsIsPipeTakenClassifiesTheRealCreateError is the runtime half of
// TestPipeNameTakenCodeCoversTheCreateRace, and it is the test whose absence let
// a dead error mapping ship.
//
// It bypasses Listen's probe dial and calls winio.ListenPipe twice on one name,
// which is exactly the FILE_CREATE collision a racing daemon causes. The error
// that comes back must be classified as "taken" — if isPipeTaken is ever
// rewritten against the wrong error type again, this fails here rather than
// silently turning ErrAlreadyRunning into a raw NTSTATUS string in the user's
// face.
func TestWindowsIsPipeTakenClassifiesTheRealCreateError(t *testing.T) {
	ep := testEndpoint(t)
	sddl, err := windowsTransport{}.securityDescriptor()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &winio.PipeConfig{SecurityDescriptor: sddl}
	ln, err := winio.ListenPipe(ep.Addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	_, err = winio.ListenPipe(ep.Addr, cfg)
	if err == nil {
		t.Fatal("winio.ListenPipe created a second first-instance of a live pipe; the single-instance assumption is wrong")
	}
	if !isPipeTaken(err) {
		t.Fatalf("isPipeTaken(%#v) = false for a real FILE_CREATE collision (%v); Listen would return this raw instead of ErrAlreadyRunning", err, err)
	}
}

// TestWindowsRacingListenIsAlreadyRunning drives the same collision through the
// public API, so the mapping is pinned at the contract and not only at the
// helper. clearStale's probe cannot see the other owner here because the pipe
// has no connected server yet, which is precisely the window the create-race
// mapping exists to cover.
func TestWindowsRacingListenIsAlreadyRunning(t *testing.T) {
	ep := testEndpoint(t)
	sddl, err := windowsTransport{}.securityDescriptor()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := winio.ListenPipe(ep.Addr, &winio.PipeConfig{SecurityDescriptor: sddl})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := DefaultTransport().Listen(context.Background(), ep); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("Listen over a name somebody else created: err = %v, want ErrAlreadyRunning", err)
	}
}

// TestWindowsListenHonoursACancelledContext pins the one place a context could
// be accepted and ignored: winio.ListenPipe takes none, so Listen has to check
// it by hand. The Unix side gets this free from lc.Listen(ctx, ...).
func TestWindowsListenHonoursACancelledContext(t *testing.T) {
	ep := testEndpoint(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ln, err := DefaultTransport().Listen(ctx, ep)
	if err == nil {
		_ = ln.Close()
		t.Fatal("Listen created a pipe for a cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// And nothing was created on the way out.
	if _, err := DefaultTransport().Dial(context.Background(), ep); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("a cancelled Listen left something behind: dial err = %v", err)
	}
}

// TestWindowsDefaultEndpointIsPerAccountOrAnError pins the removal of the
// USERNAME fallback. sanitizePipeID turns an unusable identity into the literal
// "default", so the old fallback could hand two accounts on one machine the same
// `\\.\pipe\hv-default` control channel with a nil error. The name must contain
// this account's real SID, or DefaultEndpoint must fail.
func TestWindowsDefaultEndpointIsPerAccountOrAnError(t *testing.T) {
	ep, err := DefaultEndpoint()
	if err != nil {
		return // an honest failure is the other acceptable outcome
	}
	if strings.HasSuffix(ep.Addr, "hv-default") {
		t.Fatalf("endpoint %q is not per-account; two users would share one control channel", ep.Addr)
	}
	sid, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ep.Addr, sid) {
		t.Fatalf("endpoint %q does not contain this account's SID %q", ep.Addr, sid)
	}
}
