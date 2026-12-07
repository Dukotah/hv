package main

import (
	"testing"

	"github.com/Dukotah/hv/internal/hv/daemon"
)

func sessions(pairs ...[2]string) []daemon.SessionInfo {
	out := make([]daemon.SessionInfo, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, daemon.SessionInfo{ID: p[0], Name: p[1]})
	}
	return out
}

// An exact name must win over a prefix match, or `hv attach api` becomes
// ambiguous the moment someone starts a session called "api-worker" — and the
// session the user named by its full name is unreachable.
func TestPickSessionPrefersAnExactNameOverAPrefix(t *testing.T) {
	list := sessions([2]string{"s1", "api"}, [2]string{"s2", "api-worker"})
	got, err := pickSession(list, "api")
	if err != nil || got != "s1" {
		t.Fatalf("pickSession(api) = %q, %v; want s1", got, err)
	}
}

// An ambiguous prefix must be an error. Picking one would send keystrokes to
// whichever of two live agents happened to sort first.
func TestPickSessionRefusesAnAmbiguousPrefix(t *testing.T) {
	list := sessions([2]string{"s1", "apple"}, [2]string{"s2", "apricot"})
	if _, err := pickSession(list, "ap"); err == nil {
		t.Fatal("pickSession resolved an ambiguous prefix; want an error")
	}
}

// With no argument, one session is unambiguous and several are not. Attaching
// to an arbitrary one of several is the same wrong-agent bug as above.
func TestPickSessionWithNoArgumentOnlyResolvesASingleSession(t *testing.T) {
	if got, err := pickSession(sessions([2]string{"only", "x"}), ""); err != nil || got != "only" {
		t.Fatalf("single session: got %q, %v", got, err)
	}
	if _, err := pickSession(sessions([2]string{"a", "x"}, [2]string{"b", "y"}), ""); err == nil {
		t.Fatal("no-argument attach picked one of two sessions; want an error")
	}
}

// An id prefix has to work too: ids are long and nobody types one in full.
func TestPickSessionResolvesAnIDPrefix(t *testing.T) {
	list := sessions([2]string{"7f3a9c21", "thing"})
	if got, err := pickSession(list, "7f3a"); err != nil || got != "7f3a9c21" {
		t.Fatalf("pickSession(7f3a) = %q, %v", got, err)
	}
}

func TestPickSessionOnAnEmptyFleetIsAnError(t *testing.T) {
	if _, err := pickSession(nil, "whatever"); err == nil {
		t.Fatal("pickSession on no sessions returned success")
	}
}

// A junk or absent COLUMNS must yield 0 (meaning "the daemon's default"), never
// a nonsense grid: a session created 0x0 or -1 wide is unusable, and a session
// created at a wrong-but-plausible size paints off the edge until the first
// resize.
func TestTerminalSizeFallsBackToZeroRatherThanGuessing(t *testing.T) {
	t.Setenv("COLUMNS", "not-a-number")
	t.Setenv("LINES", "-5")
	if c, r := terminalSize(0, 0); c != 0 || r != 0 {
		t.Fatalf("terminalSize with junk env = %d,%d; want 0,0", c, r)
	}
	t.Setenv("COLUMNS", "120")
	t.Setenv("LINES", "40")
	if c, r := terminalSize(0, 0); c != 120 || r != 40 {
		t.Fatalf("terminalSize from env = %d,%d; want 120,40", c, r)
	}
	// An explicit flag beats the environment.
	if c, r := terminalSize(80, 24); c != 80 || r != 24 {
		t.Fatalf("terminalSize with flags = %d,%d; want 80,24", c, r)
	}
}

// Two consoles on one machine must not share a client name: the Manager applies
// the smallest-attached-viewport rule per client, so a shared name makes one
// console's resize silently clamp the other's.
func TestClientNameIsStableWithinAProcess(t *testing.T) {
	if got := clientName(); got == "" {
		t.Fatal("clientName is empty")
	}
	if a, b := clientName(), clientName(); a != b {
		t.Fatalf("clientName is not stable within a process: %q vs %q", a, b)
	}
}
