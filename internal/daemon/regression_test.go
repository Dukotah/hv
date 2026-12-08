package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestLosingTheSingleInstanceRaceLeavesTheWinnersSocket pins the fix for a
// start that loses the single-instance race deleting the LIVE daemon's socket.
//
// The shape is exactly the documented cmd/hv wiring: construct a Server, call
// Listen, get ErrAlreadyRunning, and still call Shutdown on the way out. Before
// the fix, cleanupEndpoint unlinked unconditionally and the surviving daemon
// became unreachable — running, holding the user's panes, dialable by nobody.
func TestLosingTheSingleInstanceRaceLeavesTheWinnersSocket(t *testing.T) {
	ep := testEndpoint(t)
	owner := NewServer(ServerOptions{Endpoint: ep})
	if err := owner.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	go func() { _ = owner.Serve(context.Background()) }()
	t.Cleanup(func() { _ = owner.Shutdown(context.Background()) })
	waitDialable(t, ep)

	loser := NewServer(ServerOptions{Endpoint: ep})
	if err := loser.Listen(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Listen = %v, want ErrAlreadyRunning", err)
	}
	if err := loser.Shutdown(context.Background()); err != nil {
		t.Fatalf("loser Shutdown: %v", err)
	}

	assertEndpointStillExists(t, ep)
	c, err := Dial(context.Background(), ClientOptions{Endpoint: ep, Name: "t"})
	if err != nil {
		t.Fatalf("live daemon unreachable after a failed start shut down: %v", err)
	}
	defer c.Close()
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

// TestShutdownWithoutListenLeavesTheEndpointAlone is the same rule for a server
// that was never started at all.
func TestShutdownWithoutListenLeavesTheEndpointAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		// This one is irreducibly filesystem-shaped: it plants a regular file
		// where the endpoint would be and checks Shutdown does not delete it.
		// A named pipe has no filesystem entry, so there is nothing to plant
		// and removeEndpoint is a documented no-op there.
		t.Skip("unix-socket specific: a named pipe endpoint is not a filesystem object")
	}
	path := filepath.Join(t.TempDir(), "hv.sock")
	if err := os.WriteFile(path, []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerOptions{Endpoint: Endpoint{Addr: path}})
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("Shutdown deleted a path it never bound: %v", err)
	}
}

// TestCloseDuringAnEventStormDoesNotPanic pins the fix for Client.Close closing
// the event channel underneath readLoop, which is a "send on closed channel"
// panic in the client process. Run with -race, where it was a reported data
// race on every iteration before the fix.
func TestCloseDuringAnEventStormDoesNotPanic(t *testing.T) {
	for i := 0; i < 30; i++ {
		func() {
			ep := testEndpoint(t)
			srv := NewServer(ServerOptions{Endpoint: ep})
			srv.Replace(VerbPing, func(_ context.Context, c *Conn, _ json.RawMessage) (any, error) {
				go func() {
					for n := 0; n < 500; n++ {
						if c.SendEvent(EventPaneOutput, &PaneOutputEvent{}) != nil {
							return
						}
					}
				}()
				return &PingResponse{}, nil
			})
			if err := srv.Listen(context.Background()); err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve(context.Background()) }()
			defer func() { _ = srv.Shutdown(context.Background()) }()

			cl, err := Dial(context.Background(), ClientOptions{Endpoint: ep, Name: "t", EventBuffer: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cl.Ping(context.Background()); err != nil {
				t.Fatal(err)
			}
			drained := make(chan struct{})
			go func() {
				defer close(drained)
				for range cl.Events() {
				}
			}()
			_ = cl.Close()
			select {
			case <-drained:
			case <-time.After(5 * time.Second):
				t.Fatal("the event channel was never closed after Close")
			}
		}()
	}
}

// TestDecoderSurvivesAFloodOfBlankLines pins the de-recursion of Decode. A peer
// that sends nothing but newlines used to recurse once per line, so a megabyte
// of '\n' grew the stack until the runtime killed the process — an
// unrecoverable fatal error, not a panic a handler could absorb.
func TestDecoderSurvivesAFloodOfBlankLines(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString(strings.Repeat("\n", 300000))
	buf.WriteString(`{"proto":1,"type":"req","id":"r1","verb":"ping"}` + "\n")

	d := NewDecoder(&buf)
	f, err := d.Decode()
	if err != nil {
		t.Fatalf("decode after a blank-line flood: %v", err)
	}
	if f.Verb != VerbPing || f.ID != "r1" {
		t.Fatalf("frame = %+v", f)
	}
	if _, err := d.Decode(); !errors.Is(err, io.EOF) {
		t.Fatalf("after the last frame: err = %v, want io.EOF", err)
	}
}

func waitDialable(t *testing.T, ep Endpoint) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := DefaultTransport().Dial(context.Background(), ep)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("daemon never became dialable")
}
