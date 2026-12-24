//go:build windows

package daemon

import (
	"context"
	"testing"
)

// InspectEndpoint must pass the pipe the transport makes, read off the live
// object, by the same rules assertEndpointIsPrivate holds it to.
func TestWindowsInspectEndpointPassesWhatListenMakes(t *testing.T) {
	ep := testEndpoint(t)
	ln, err := DefaultTransport().Listen(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// An accept must be pending for the descriptor to be readable by name
	// (see TestWindowsPipeDACLIsWhatWeIntended).
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	r := InspectEndpoint(ep)
	if !r.Exists || len(r.Problems) > 0 || r.Private == "" {
		t.Fatalf("a pipe Listen made should inspect clean: %+v", r)
	}
}

func TestWindowsInspectEndpointNothingThere(t *testing.T) {
	r := InspectEndpoint(testEndpoint(t))
	if r.Exists || len(r.Problems) > 0 {
		t.Fatalf("a missing pipe is neither a problem nor present: %+v", r)
	}
}
