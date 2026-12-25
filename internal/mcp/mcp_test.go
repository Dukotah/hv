package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/agentapi/agentapitest"
	"github.com/Dukotah/hv/internal/daemon"
)

// client drives a Server over a pair of pipes, exactly as an MCP host does over
// a child's stdin and stdout.
type client struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Scanner
	next int
	done chan error
}

func startServer(t *testing.T, open Opener) *client {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := &Server{Open: open, Version: "test"}
	c := &client{t: t, in: inW, out: bufio.NewScanner(outR), done: make(chan error, 1)}
	c.out.Buffer(make([]byte, 0, 64<<10), 16<<20)
	go func() {
		err := srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
		c.done <- err
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case err := <-c.done:
			if err != nil {
				t.Errorf("Serve returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return after stdin closed")
		}
	})
	return c
}

func (c *client) send(v any) {
	c.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("write to server: %v", err)
	}
}

// request sends a request and returns its id.
func (c *client) request(method string, params any) int {
	c.next++
	m := map[string]any{"jsonrpc": "2.0", "id": c.next, "method": method}
	if params != nil {
		m["params"] = params
	}
	c.send(m)
	return c.next
}

// read returns the next message from the server, with a deadline.
func (c *client) read(within time.Duration) map[string]any {
	c.t.Helper()
	got := make(chan map[string]any, 1)
	go func() {
		if !c.out.Scan() {
			got <- nil
			return
		}
		var m map[string]any
		if err := json.Unmarshal(c.out.Bytes(), &m); err != nil {
			c.t.Errorf("server wrote a line that is not JSON: %q", c.out.Text())
		}
		got <- m
	}()
	select {
	case m := <-got:
		if m == nil {
			c.t.Fatal("server closed its output")
		}
		return m
	case <-time.After(within):
		c.t.Fatalf("no message from the server within %s", within)
	}
	return nil
}

// response reads until the response to id, skipping notifications.
func (c *client) response(id int, within time.Duration) map[string]any {
	c.t.Helper()
	end := time.Now().Add(within)
	for {
		m := c.read(time.Until(end))
		if m["jsonrpc"] != "2.0" {
			c.t.Fatalf("message without jsonrpc 2.0: %v", m)
		}
		if _, isNote := m["method"]; isNote {
			continue
		}
		if fmt.Sprint(m["id"]) == fmt.Sprint(id) {
			return m
		}
		c.t.Fatalf("got a response for id %v while waiting for %d: %v", m["id"], id, m)
	}
}

func (c *client) call(tool string, args map[string]any, within time.Duration) map[string]any {
	c.t.Helper()
	id := c.request("tools/call", map[string]any{"name": tool, "arguments": args})
	m := c.response(id, within)
	if m["error"] != nil {
		c.t.Fatalf("tools/call %s: protocol error %v", tool, m["error"])
	}
	return m["result"].(map[string]any)
}

func structured(t *testing.T, res map[string]any) map[string]any {
	t.Helper()
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("result has no structuredContent: %v", res)
	}
	return sc
}

func textOf(res map[string]any) string {
	var b strings.Builder
	for _, c := range res["content"].([]any) {
		b.WriteString(c.(map[string]any)["text"].(string))
	}
	return b.String()
}

func notRunning(context.Context, bool) (*agentapi.API, func(), error) {
	return nil, func() {}, fmt.Errorf("dial: %w", daemon.ErrNotRunning)
}

// TestProtocolHandshakeAndToolList covers what every host does first, with no
// daemon at all.
func TestProtocolHandshakeAndToolList(t *testing.T) {
	c := startServer(t, notRunning)

	id := c.request("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1"},
	})
	init := c.response(id, 5*time.Second)["result"].(map[string]any)
	if init["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v", init["protocolVersion"])
	}
	if _, ok := init["capabilities"].(map[string]any)["tools"]; !ok {
		t.Errorf("capabilities do not advertise tools: %v", init["capabilities"])
	}
	if init["serverInfo"].(map[string]any)["name"] != "hv" {
		t.Errorf("serverInfo = %v", init["serverInfo"])
	}
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

	// An older client gets its own version back; an unknown one gets ours.
	id = c.request("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	if v := c.response(id, 5*time.Second)["result"].(map[string]any)["protocolVersion"]; v != "2024-11-05" {
		t.Errorf("an older supported version was not echoed: %v", v)
	}
	id = c.request("initialize", map[string]any{"protocolVersion": "1999-01-01"})
	if v := c.response(id, 5*time.Second)["result"].(map[string]any)["protocolVersion"]; v != ProtocolVersion {
		t.Errorf("an unknown version must be answered with ours, got %v", v)
	}

	id = c.request("tools/list", nil)
	list := c.response(id, 5*time.Second)["result"].(map[string]any)["tools"].([]any)
	want := map[string]bool{"list_agents": false, "list_chats": false, "agent_status": false, "peek_agent": false, "send_to_agent": false, "wait_for_agent": false, "start_agent": false, "stop_agent": false, "list_worktrees": false, "remove_worktree": false, "list_queued": false, "cancel_queued": false, "start_recording": false, "stop_recording": false}
	for _, raw := range list {
		tl := raw.(map[string]any)
		name := tl["name"].(string)
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected tool %q", name)
		}
		want[name] = true
		if d, _ := tl["description"].(string); len(d) < 40 {
			t.Errorf("tool %s has no real description: %q", name, d)
		}
		if tl["inputSchema"].(map[string]any)["type"] != "object" {
			t.Errorf("tool %s inputSchema is not an object schema", name)
		}
		ann := tl["annotations"].(map[string]any)
		live := name == "send_to_agent" || name == "stop_agent"
		if live && (ann["destructiveHint"] != true || !strings.Contains(tl["description"].(string), "LIVE AGENT")) {
			t.Errorf("%s acts on a live agent and must say so: %v", name, ann)
		}
		if name == "remove_worktree" && ann["destructiveHint"] != true {
			t.Errorf("remove_worktree can lose work and must be marked destructive: %v", ann)
		}
		if name == "start_recording" && !strings.Contains(tl["description"].(string), "SECRETS") {
			t.Errorf("start_recording must say a recording holds secrets: %q", tl["description"])
		}
		acts := name == "start_agent" || name == "remove_worktree" || name == "cancel_queued" || name == "start_recording" || name == "stop_recording"
		if !live && !acts && ann["readOnlyHint"] != true {
			t.Errorf("%s only reads and must be marked readOnlyHint", name)
		}
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("tool %s is missing from tools/list", name)
		}
	}

	// No daemon: list_agents is an answer, not an error; a named agent is.
	res := c.call("list_agents", map[string]any{}, 5*time.Second)
	if res["isError"] == true || structured(t, res)["daemon"] != false {
		t.Errorf("list_agents with no daemon = %v", res)
	}
	res = c.call("agent_status", map[string]any{"agent": "x"}, 5*time.Second)
	if res["isError"] != true || !strings.Contains(textOf(res), "not running") {
		t.Errorf("agent_status with no daemon = %v", res)
	}
	// A typo in an argument is an error the model can read.
	res = c.call("agent_status", map[string]any{"agnet": "x"}, 5*time.Second)
	if res["isError"] != true || !strings.Contains(textOf(res), "agnet") {
		t.Errorf("an unknown argument was not reported: %v", res)
	}

	// Protocol errors.
	id = c.request("tools/call", map[string]any{"name": "no_such_tool"})
	if e := c.response(id, 5*time.Second)["error"].(map[string]any); e["code"].(float64) != codeInvalidParams {
		t.Errorf("unknown tool error = %v", e)
	}
	id = c.request("resources/list", nil)
	if e := c.response(id, 5*time.Second)["error"].(map[string]any); e["code"].(float64) != codeMethodNotFound {
		t.Errorf("unknown method error = %v", e)
	}
	if _, err := c.in.Write([]byte("{not json\n")); err != nil {
		t.Fatal(err)
	}
	if e := c.read(5 * time.Second)["error"].(map[string]any); e["code"].(float64) != codeParse {
		t.Errorf("parse error = %v", e)
	}
	id = c.request("ping", nil)
	if m := c.response(id, 5*time.Second); m["error"] != nil {
		t.Errorf("ping = %v", m)
	}
}

// TestMain lets the test binary double as the fake agent (see
// agentapitest.FakeAgent).
func TestMain(m *testing.M) { agentapitest.Main(m) }

// TestToolsDriveAFakeAgent runs the tools against a real daemon and the fake
// agent: start with a prompt, wait, peek, send, cancel a wait, stop.
func TestToolsDriveAFakeAgent(t *testing.T) {
	cmd, dir, _, reg := agentapitest.FakeAgent(t)
	d := agentapitest.StartDaemon(t)
	open := func(ctx context.Context, start bool) (*agentapi.API, func(), error) {
		c, err := daemon.Dial(ctx, daemon.ClientOptions{Endpoint: d.Endpoint, Name: "mcp-test"})
		if err != nil {
			return nil, func() {}, err
		}
		return &agentapi.API{Conn: c, Registry: reg, DefaultCommand: cmd}, func() { _ = c.Close() }, nil
	}
	c := startServer(t, open)
	c.response(c.request("initialize", map[string]any{"protocolVersion": ProtocolVersion}), 5*time.Second)

	res := c.call("start_agent", map[string]any{"dir": dir, "name": "w1", "prompt": "build it"}, 60*time.Second)
	if res["isError"] == true {
		t.Fatalf("start_agent: %s", textOf(res))
	}
	if sc := structured(t, res); sc["promptSent"] != true {
		t.Fatalf("start_agent did not send the prompt: %v", sc)
	}

	res = c.call("wait_for_agent", map[string]any{"agents": []string{"w1"}, "for": "idle", "timeout_seconds": 15, "interval_seconds": 0.1}, 20*time.Second)
	sc := structured(t, res)
	if sc["matched"] != true || sc["agent"].(map[string]any)["state"] != "idle" {
		t.Fatalf("wait_for_agent = %v", sc)
	}

	res = c.call("peek_agent", map[string]any{"agent": "w1"}, 10*time.Second)
	if !strings.Contains(textOf(res), "done: build it") {
		t.Fatalf("peek_agent text = %q", textOf(res))
	}

	// Pipelined without waiting for answers: a send, then a level-triggered
	// wait for idle. The wait must run AFTER the send (acting calls are
	// ordered), so it returns at the end of the new task — not at once,
	// because the agent happened to be idle when the wait arrived.
	sendID := c.request("tools/call", map[string]any{"name": "send_to_agent", "arguments": map[string]any{"agent": "w1", "text": "pipelined"}})
	waitID := c.request("tools/call", map[string]any{"name": "wait_for_agent", "arguments": map[string]any{"agents": []string{"w1"}, "for": "idle", "timeout_seconds": 15, "interval_seconds": 0.1}})
	if m := c.response(sendID, 15*time.Second); m["result"].(map[string]any)["isError"] == true {
		t.Fatalf("pipelined send: %v", m)
	}
	if m := c.response(waitID, 20*time.Second); structured(t, m["result"].(map[string]any))["previous"] != "working" {
		t.Fatalf("the pipelined wait did not wait for the end of the task the send started: %v", m)
	}
	if res = c.call("peek_agent", map[string]any{"agent": "w1"}, 10*time.Second); !strings.Contains(textOf(res), "done: pipelined") {
		t.Fatalf("after the pipelined wait the screen is %q", textOf(res))
	}
	res = c.call("peek_agent", map[string]any{"agent": "w1", "grep": "DONE: B"}, 10*time.Second)
	if txt := textOf(res); strings.Contains(txt, "done: build it") || !strings.Contains(txt, "0 match(es)") {
		t.Fatalf("peek_agent grep with a capital must match exactly: %q", txt)
	}
	res = c.call("peek_agent", map[string]any{"agent": "w1", "grep": "done: b.ild", "regex": true}, 10*time.Second)
	if txt := textOf(res); !strings.Contains(txt, "done: build it") || strings.Contains(txt, "done: pipelined") {
		t.Fatalf("peek_agent grep = %q; want only the matching line", txt)
	}
	if g, _ := structured(t, res)["grep"].(map[string]any); g == nil || len(g["matches"].([]any)) != 1 {
		t.Fatalf("peek_agent grep structured = %v", structured(t, res))
	}
	if res = c.call("peek_agent", map[string]any{"agent": "w1", "grep": "(", "regex": true}, 10*time.Second); res["isError"] != true {
		t.Fatalf("a broken regex is not an error: %v", res)
	}

	res = c.call("list_agents", map[string]any{}, 10*time.Second)
	agents := structured(t, res)["agents"].([]any)
	if len(agents) != 1 || agents[0].(map[string]any)["harness"] != "fakeagent" {
		t.Fatalf("list_agents = %v", agents)
	}

	res = c.call("send_to_agent", map[string]any{"agent": "w1", "text": "ask"}, 15*time.Second)
	if res["isError"] == true {
		t.Fatalf("send_to_agent: %s", textOf(res))
	}
	res = c.call("wait_for_agent", map[string]any{"for": "waiting", "timeout_seconds": 15, "interval_seconds": 0.1}, 20*time.Second)
	if structured(t, res)["agent"].(map[string]any)["state"] != "needs_input" {
		t.Fatalf("wait for waiting = %v", structured(t, res))
	}
	res = c.call("peek_agent", map[string]any{"agent": "w1"}, 10*time.Second)
	if !strings.Contains(textOf(res), "It is asking (approval)") {
		t.Errorf("peek on a blocked agent does not name the prompt: %q", textOf(res))
	}
	// Refused without force: an error result, and nothing typed.
	res = c.call("send_to_agent", map[string]any{"agent": "w1", "text": "1"}, 10*time.Second)
	if res["isError"] != true || !strings.Contains(textOf(res), "refused") {
		t.Fatalf("send_to_agent into a prompt without force = %v", res)
	}

	// A timed-out wait is a result, not an error.
	res = c.call("wait_for_agent", map[string]any{"agents": []string{"w1"}, "for": "done", "timeout_seconds": 0.3, "interval_seconds": 0.1}, 10*time.Second)
	if res["isError"] == true || structured(t, res)["timedOut"] != true {
		t.Fatalf("a timed-out wait = %v", res)
	}

	// Cancellation: a long wait is cancelled, gets no response, and the
	// server keeps answering.
	waitID = c.request("tools/call", map[string]any{"name": "wait_for_agent", "arguments": map[string]any{"agents": []string{"w1"}, "for": "done", "timeout_seconds": 60}})
	time.Sleep(200 * time.Millisecond)
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": waitID}})
	pingID := c.request("ping", nil)
	if m := c.read(5 * time.Second); fmt.Sprint(m["id"]) != fmt.Sprint(pingID) {
		t.Fatalf("after cancelling a wait the next message was %v; want the ping's response and nothing for the cancelled call", m)
	}

	// A stop sent just before the host closes stdin still finishes and is
	// still answered: reporting it failed after it killed the agent would be
	// a lie about a destructive action.
	stopID := c.request("tools/call", map[string]any{"name": "stop_agent", "arguments": map[string]any{"agent": "w1", "force": true}})
	_ = c.in.Close()
	m := c.response(stopID, 15*time.Second)
	if r := m["result"].(map[string]any); r["isError"] == true || structured(t, r)["stopped"] != true {
		t.Fatalf("stop_agent racing a closed stdin = %v", m)
	}
	list, err := d.Dial(t).ListSessions(context.Background())
	if err != nil || len(list) != 0 {
		t.Fatalf("after stop_agent the daemon still has %v (%v)", list, err)
	}
}
