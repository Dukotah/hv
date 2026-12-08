package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The fields added for the point release are ADDITIVE: the daemon that keeps a
// user's agents alive routinely runs an older build than the client talking
// to it, and the other way round. These tests pin both directions at the JSON
// level, which is the whole of the compatibility contract (ProtoVersion is
// unchanged, and encoding/json ignores fields it does not know).

// oldPaneInfo is PaneInfo as v0.1.0 shipped it.
type oldPaneInfo struct {
	ID       string   `json:"id"`
	PID      int      `json:"pid,omitempty"`
	Exited   bool     `json:"exited,omitempty"`
	ExitCode int      `json:"exitCode"`
	ExitErr  string   `json:"exitErr,omitempty"`
	Command  []string `json:"command,omitempty"`
}

func TestExitedAtIsAdditive(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	// New daemon -> old client: the old client decodes and simply ignores it.
	b, err := json.Marshal(PaneInfo{ID: "p1", Exited: true, ExitCode: 3, ExitErr: "exit status 3", ExitedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	var old oldPaneInfo
	if err := json.Unmarshal(b, &old); err != nil || !old.Exited || old.ExitCode != 3 {
		t.Fatalf("an old client cannot read a new daemon's pane: %+v, %v (%s)", old, err, b)
	}

	// Old daemon -> new client: no exitedAt reads as unknown (zero), never as
	// a time.
	b, _ = json.Marshal(oldPaneInfo{ID: "p1", Exited: true, ExitCode: 3})
	var neu PaneInfo
	if err := json.Unmarshal(b, &neu); err != nil || !neu.ExitedAt.IsZero() || neu.ExitCode != 3 {
		t.Fatalf("a new client misreads an old daemon's pane: %+v, %v", neu, err)
	}

	// A running pane does not send the field at all.
	b, _ = json.Marshal(PaneInfo{ID: "p1", ExitCode: -1})
	if strings.Contains(string(b), "exitedAt") {
		t.Fatalf("a running pane carries exitedAt: %s", b)
	}
}
