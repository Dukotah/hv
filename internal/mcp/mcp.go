// Package mcp is `hv mcp`: a Model Context Protocol server, over stdio, that
// lets an AI agent drive a fleet of other agents through hv — list them, read
// one's screen, type into one, wait for one, start and stop them.
//
// It is JSON-RPC 2.0, one message per line on stdin/stdout, written by hand
// against the stdlib: the protocol surface a tools-only server needs is small
// (initialize, ping, tools/list, tools/call, and cancellation), and a
// dependency for it would be larger than the code. Every tool is a thin wrapper
// over internal/agentapi, the same code `hv status|peek|send|wait` run, so
// the server and the CLI can never disagree about an agent.
//
// Nothing but protocol messages is written to Out: diagnostics go to Log.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
)

// ProtocolVersion is the newest MCP revision this server implements.
const ProtocolVersion = "2025-06-18"

// supportedVersions are the revisions whose tools surface this server speaks.
// A client asking for one of them gets it echoed back; any other request is
// answered with [ProtocolVersion], and the client decides whether to go on.
var supportedVersions = map[string]bool{
	"2025-06-18": true,
	"2025-03-26": true,
	"2024-11-05": true,
}

// Opener connects the agent API to the daemon for one tool call. start asks it
// to start a daemon when none is running (only start_agent does); otherwise it
// must not, and returns an error wrapping daemon.ErrNotRunning. release is
// always safe to call.
type Opener func(ctx context.Context, start bool) (api *agentapi.API, release func(), err error)

// Server is one MCP session over a pair of streams.
type Server struct {
	Open Opener
	// Guard, when set, may refuse a call before it runs: its error is the
	// tool's result.
	Guard func(ctx context.Context, tool string, args json.RawMessage) error
	// Started, when set, is told of each agent start_agent has created.
	Started func(agentapi.Agent) error
	// WorktreeBy is who start_agent's worktrees are recorded as made by
	// (internal/worktree; "" is the user). When it is the overseer,
	// remove_worktree removes only the overseer's own.
	WorktreeBy string
	// Chats lists every agent chat on the machine as a JSON document, with how
	// many there are. nil leaves list_chats answering that it cannot.
	Chats   func(ctx context.Context) (doc json.RawMessage, n int, err error)
	Version string    // reported as serverInfo.version
	Log     io.Writer // diagnostics; nil discards

	out     *json.Encoder
	outMu   sync.Mutex
	mu      sync.Mutex
	running map[string]context.CancelFunc
	wg      sync.WaitGroup
	proto   string
	// barrier is closed when every call that ACTS on agents (send, start,
	// stop) received so far has finished. Every call waits on the barrier as
	// it stood when the call arrived, and an acting call replaces it. So a
	// host that sends send_to_agent and then, without waiting, peek_agent or
	// wait_for_agent gets the read AFTER the write, as it wrote them, while
	// reads among themselves still run side by side.
	barrier chan struct{}
}

// ShutdownGrace is how long calls in flight may run on after stdin closes.
const ShutdownGrace = 5 * time.Second

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// Serve reads requests from in and writes responses to out until in ends or
// ctx is cancelled. Tool calls run concurrently, so a long wait_for_agent does
// not block a ping or a cancellation; responses may therefore arrive out of
// order, which JSON-RPC allows. Calls that act on agents are ordered, though:
// see [Server.barrier].
//
// When in ends — a host shutting the server down closes its stdin — calls in
// flight get [ShutdownGrace] to finish and answer before they are cancelled,
// so a stop_agent that was sent just before the close is not reported as
// failed after it has already killed the agent.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.out = json.NewEncoder(out)
	s.running = map[string]context.CancelFunc{}
	s.barrier = closedChan()
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		finished := make(chan struct{})
		go func() { s.wg.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-ctx.Done():
		case <-time.After(ShutdownGrace):
		}
		cancel()
		s.wg.Wait()
	}()

	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(trim(line)) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			s.reply(response{ID: json.RawMessage("null"), Error: &rpcError{Code: codeParse, Message: "parse error: " + err.Error()}})
			continue
		}
		s.dispatch(ctx, req)
		if ctx.Err() != nil {
			break
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func trim(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
		b = b[1:]
	}
	return b
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		fmt.Fprintf(s.Log, "hv mcp: "+format+"\n", args...)
	}
}

func (s *Server) reply(r response) {
	r.JSONRPC = "2.0"
	if len(r.ID) == 0 {
		r.ID = json.RawMessage("null")
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if err := s.out.Encode(r); err != nil {
		s.logf("writing a response: %v", err)
	}
}

func (s *Server) notify(method string, params any) {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if err := s.out.Encode(notification{JSONRPC: "2.0", Method: method, Params: params}); err != nil {
		s.logf("writing a notification: %v", err)
	}
}

func (s *Server) dispatch(ctx context.Context, req request) {
	isNotification := len(req.ID) == 0
	if req.JSONRPC != "2.0" || req.Method == "" {
		if !isNotification {
			s.reply(response{ID: req.ID, Error: &rpcError{Code: codeInvalidRequest, Message: "not a JSON-RPC 2.0 request"}})
		}
		return
	}
	switch req.Method {
	case "initialize":
		s.reply(response{ID: req.ID, Result: s.initialize(req.Params)})
	case "ping":
		s.reply(response{ID: req.ID, Result: struct{}{}})
	case "tools/list":
		s.reply(response{ID: req.ID, Result: map[string]any{"tools": toolList()}})
	case "tools/call":
		if isNotification {
			return
		}
		s.startCall(ctx, req)
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &p) == nil {
			s.mu.Lock()
			if c := s.running[string(p.RequestID)]; c != nil {
				c()
			}
			s.mu.Unlock()
		}
	default:
		if isNotification {
			// notifications/initialized and anything else one-way: nothing
			// to answer, and an unknown notification must be ignored.
			return
		}
		s.reply(response{ID: req.ID, Error: &rpcError{Code: codeMethodNotFound, Message: "method not found: " + req.Method}})
	}
}

func (s *Server) initialize(raw json.RawMessage) map[string]any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(raw, &p)
	v := ProtocolVersion
	if supportedVersions[p.ProtocolVersion] {
		v = p.ProtocolVersion
	}
	s.mu.Lock()
	s.proto = v
	s.mu.Unlock()
	version := s.Version
	if version == "" {
		version = "dev"
	}
	return map[string]any{
		"protocolVersion": v,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": "hv", "title": "hv agent fleet", "version": version},
		"instructions":    instructions,
	}
}

// instructions is sent at initialize: how to use these tools well, for the
// model on the other end.
const instructions = `hv runs coding agents (Claude Code and others) in background panes that outlive any terminal. These tools let you supervise them: start an agent in a project, hand it a task, sleep until it needs you or finishes, read its screen, answer it.

Typical loop: start_agent(dir, prompt) for each worker -> wait_for_agent(for="stopped") to sleep until any worker stops working -> peek_agent to read why -> send_to_agent to answer or give the next task -> repeat. Prefer wait_for_agent over polling agent_status.

send_to_agent and stop_agent act on LIVE agents. send_to_agent refuses (and types nothing) unless the agent is idle at an empty prompt; never use force=true to answer a permission prompt you have not read with peek_agent.`

func (s *Server) startCall(ctx context.Context, req request) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.reply(response{ID: req.ID, Error: &rpcError{Code: codeInvalidParams, Message: "bad tools/call params: " + err.Error()}})
		return
	}
	t, ok := toolByName(p.Name)
	if !ok {
		s.reply(response{ID: req.ID, Error: &rpcError{Code: codeInvalidParams, Message: "unknown tool: " + p.Name}})
		return
	}
	cctx, cancel := context.WithCancel(ctx)
	key := string(req.ID)
	s.mu.Lock()
	s.running[key] = cancel
	prior := s.barrier
	var mine chan struct{}
	if t.acts() {
		mine = make(chan struct{})
		s.barrier = mine
	}
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, key)
			s.mu.Unlock()
			cancel()
		}()
		if mine != nil {
			defer close(mine)
		}
		select {
		case <-prior:
		case <-cctx.Done():
			if ctx.Err() == nil {
				return // cancelled by the client before it began: no answer
			}
		}
		var progress func(msg string)
		if len(p.Meta.ProgressToken) > 0 && string(p.Meta.ProgressToken) != "null" {
			n := 0
			progress = func(msg string) {
				n++
				s.notify("notifications/progress", map[string]any{
					"progressToken": p.Meta.ProgressToken, "progress": n, "message": msg,
				})
			}
		}
		res := s.call(cctx, t, p.Arguments, progress)
		if cctx.Err() != nil && ctx.Err() == nil && errors.Is(cctx.Err(), context.Canceled) {
			// Cancelled by the client: the spec says not to answer.
			return
		}
		s.reply(response{ID: req.ID, Result: res})
	}()
}

// toolResult is a tools/call result.
type toolResult struct {
	Content           []content `json:"content"`
	StructuredContent any       `json:"structuredContent,omitempty"`
	IsError           bool      `json:"isError,omitempty"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func errorResult(err error) toolResult {
	return toolResult{Content: []content{{Type: "text", Text: "error: " + err.Error()}}, IsError: true}
}

func (s *Server) call(ctx context.Context, t tool, args json.RawMessage, progress func(string)) (res toolResult) {
	defer func() {
		if r := recover(); r != nil {
			s.logf("tool %s panicked: %v", t.Name, r)
			res = errorResult(fmt.Errorf("internal error in %s: %v", t.Name, r))
		}
	}()
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if s.Guard != nil {
		if err := s.Guard(ctx, t.Name, args); err != nil {
			return errorResult(err)
		}
	}
	return t.run(ctx, s, args, progress)
}
