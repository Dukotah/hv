package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/config"
	"github.com/Dukotah/hv/internal/overseer"
)

func gate(t *testing.T, mode overseer.Mode, in string) string {
	t.Helper()
	var b bytes.Buffer
	if code := runOverseerGate(strings.NewReader(in), &b, mode, func(_ context.Context, _ string, args json.RawMessage) error {
		if strings.Contains(string(args), "mine") {
			return errors.New("refused")
		}
		return nil
	}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, d := range []string{"allow", "ask", "deny"} {
		if strings.Contains(b.String(), `"permissionDecision":"`+d+`"`) {
			return d
		}
	}
	return b.String()
}

func TestOverseerGate(t *testing.T) {
	for _, tc := range []struct {
		mode overseer.Mode
		in   string
		want string
	}{
		{overseer.Semi, `{"tool_name":"mcp__hv__stop_agent","tool_input":{"agent":"a"}}`, "ask"},
		{overseer.Auto, `{"tool_name":"mcp__hv__stop_agent","tool_input":{"agent":"a"}}`, "allow"},
		{overseer.Watch, `{"tool_name":"mcp__hv__send_to_agent","tool_input":{"agent":"a","text":"x"}}`, "deny"},
		{overseer.Watch, `{"tool_name":"mcp__hv__list_chats","tool_input":{}}`, "allow"},
		// A person's own session, whatever the mode.
		{overseer.Auto, `{"tool_name":"mcp__hv__stop_agent","tool_input":{"agent":"mine"}}`, "deny"},
		{overseer.Semi, `{"tool_name":"mcp__hv__send_to_agent","tool_input":{"agent":"mine","text":"x"}}`, "deny"},
		// Not hv's tools, whatever they are called, and no input at all.
		{overseer.Auto, `{"tool_name":"mcp__other__list_agents","tool_input":{}}`, "ask"},
		{overseer.Auto, `{"tool_name":"Bash","tool_input":{"command":"hv kill a"}}`, "ask"},
		{overseer.Auto, ``, "ask"},
		{overseer.Watch, `garbage`, "deny"},
	} {
		if got := gate(t, tc.mode, tc.in); got != tc.want {
			t.Errorf("%s %s = %s, want %s", tc.mode, tc.in, got, tc.want)
		}
	}
}

func TestOverseerModeIsReadFreshAndFailsCareful(t *testing.T) {
	dir := t.TempDir()
	for _, k := range []string{"XDG_CONFIG_HOME", "HOME", "APPDATA"} {
		t.Setenv(k, dir)
	}
	if got := overseerMode(); got != overseer.Semi {
		t.Fatalf("no config: %s", got)
	}
	var b bytes.Buffer
	if code := runOverseerMode([]string{"auto"}, &b); code != 0 || overseerMode() != overseer.Auto {
		t.Fatalf("exit %d, mode %s", code, overseerMode())
	}
	if code := runOverseerMode([]string{"atuo"}, &b); code != exitUsage || overseerMode() != overseer.Auto {
		t.Fatalf("a typo changed the mode: exit %d, mode %s", code, overseerMode())
	}
	path, err := config.Path()
	if err != nil || !strings.HasPrefix(path, dir) {
		t.Fatalf("config path %s, %v", path, err)
	}
	for _, bad := range []string{`{"overseer_mode":"full"}`, `{broken`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := overseerMode(); got != overseer.Watch {
			t.Errorf("%s: mode %s, want watch", bad, got)
		}
	}
}

func TestNudger(t *testing.T) {
	ov := agentapi.Agent{ID: "s9", PID: 9, Command: []string{"claude", "--settings", "/c/hv-overseer-settings.json"}, Bucket: agentapi.BucketFinished}
	api := agentapi.Agent{ID: "s1", PID: 1, Name: "api\x1b", Command: []string{"claude"}, Bucket: agentapi.BucketWorking}
	var sent []string
	var fail error
	tries := 0
	send := func(_ context.Context, ref, text string) error {
		tries++
		if fail == nil {
			sent = append(sent, ref+" "+text)
		}
		return fail
	}
	n, mode, clock := &nudger{}, overseer.Semi, time.Now()
	step := func(list ...agentapi.Agent) {
		clock = clock.Add(2 * time.Second) // the daemon's poll; Windows' own clock may not move between steps
		n.step(context.Background(), list, clock, clock, mode, send)
	}
	step(api)
	if len(sent) != 0 {
		t.Fatalf("typed with no overseer: %q", sent)
	}
	step(api, ov)
	if len(sent) != 1 || !strings.Contains(sent[0], "s9 [hv] you have just started, in semi mode") {
		t.Fatalf("greeting = %q", sent)
	}
	step(api, ov)
	if len(sent) != 1 {
		t.Fatalf("typed with no news: %q", sent)
	}
	// News while the overseer is busy, then while the person is typing, waits.
	api.Bucket, ov.Bucket = agentapi.BucketFinished, agentapi.BucketWorking
	step(api, ov)
	ov.Bucket, fail = agentapi.BucketFinished, fmt.Errorf("%w: a draft", agentapi.ErrRefused)
	step(api, ov)
	if len(sent) != 1 {
		t.Fatalf("typed over the person: %q", sent)
	}
	fail = nil
	step(api, ov)
	if len(sent) != 2 || sent[1] != "s9 [hv] api  finished" {
		t.Fatalf("news = %q", sent)
	}
	mode = overseer.Auto
	step(api, ov)
	step(api, ov)
	if len(sent) != 3 || !strings.Contains(sent[2], "[hv] your mode is now auto") {
		t.Fatalf("mode change = %q", sent)
	}
	// A failure that may have typed it is not repeated.
	api.Bucket = agentapi.BucketWaiting
	fail = errors.New("write failed")
	before := tries
	step(api, ov)
	if tries != before+1 {
		t.Fatal("a second event from the same agent was dropped")
	}
	fail = nil
	step(api, ov)
	if len(sent) != 3 {
		t.Fatalf("delivered twice: %q", sent)
	}
}
