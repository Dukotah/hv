package daemon

import (
	"context"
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

// TestNotifyingClient: the Console's hello says it notifies; the daemon sees
// that while it is connected, and stops seeing it when it leaves. A client
// that does not say so (every older hv) leaves the daemon to notify.
func TestNotifyingClient(t *testing.T) {
	srv, ep := newTestServer(t, nil)
	ctx := context.Background()

	plain, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: "old-console"})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	waitFor(t, "the first client", func() bool { return len(srv.Conns()) == 1 })
	if srv.NotifyingClient() {
		t.Fatal("a client that never said it notifies counted as one")
	}

	console, err := Dial(ctx, ClientOptions{Endpoint: ep, Name: "console", Notifies: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the notifying client", srv.NotifyingClient)
	_ = console.Close()
	waitFor(t, "the notifying client to leave", func() bool { return !srv.NotifyingClient() })
}

// TestHelloNotifiesIsAdditive: an old daemon decoding a new hello, and a new
// daemon decoding an old one.
func TestHelloNotifiesIsAdditive(t *testing.T) {
	type oldHello struct {
		Proto         int    `json:"proto"`
		ClientName    string `json:"clientName,omitempty"`
		ClientVersion string `json:"clientVersion,omitempty"`
	}
	b, _ := json.Marshal(HelloRequest{Proto: ProtoVersion, ClientName: "c", Notifies: true})
	var old oldHello
	if err := json.Unmarshal(b, &old); err != nil || old.Proto != ProtoVersion {
		t.Fatalf("an old daemon cannot read a new hello: %v", err)
	}
	b, _ = json.Marshal(oldHello{Proto: ProtoVersion})
	var neu HelloRequest
	if err := json.Unmarshal(b, &neu); err != nil || neu.Notifies {
		t.Fatalf("an old hello reads as notifying: %+v, %v", neu, err)
	}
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

// TestZoomedIsAdditive: SessionInfo.Zoomed carries which pane is zoomed, if
// any. An old daemon sends nothing and a new client reads "not zoomed"; a new
// daemon's field is invisible to an old client.
func TestZoomedIsAdditive(t *testing.T) {
	// New daemon -> old client: the old shape decodes and drops the field.
	type oldSessionInfo struct {
		ID      string `json:"id"`
		Focused string `json:"focused,omitempty"`
	}
	b, err := json.Marshal(SessionInfo{ID: "s1", Focused: "p1", Zoomed: "p2"})
	if err != nil {
		t.Fatal(err)
	}
	var old oldSessionInfo
	if err := json.Unmarshal(b, &old); err != nil || old.Focused != "p1" {
		t.Fatalf("an old client cannot read a new SessionInfo: %+v, %v", old, err)
	}

	// Old daemon -> new client: absent reads as empty, never as a pane id.
	b, err = json.Marshal(oldSessionInfo{ID: "s1", Focused: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	var neu SessionInfo
	if err := json.Unmarshal(b, &neu); err != nil || neu.Zoomed != "" {
		t.Fatalf("an old SessionInfo reads as zoomed: %+v, %v", neu, err)
	}
}
