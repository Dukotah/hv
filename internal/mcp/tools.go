package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/agentapi"
	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/respond"
	"github.com/Dukotah/hv/internal/worktree"
)

// tool is one MCP tool: its listing and its implementation.
type tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations"`
	run         func(ctx context.Context, s *Server, args json.RawMessage, progress func(string)) toolResult
}

// Wait bounds. A tool call that blocks for ever is a client that hangs for
// ever, so a wait always ends; one that timed out says so and can be repeated.
const (
	defaultWaitSeconds = 120
	maxWaitSeconds     = 3600
	progressEvery      = 10 * time.Second
)

func obj(props map[string]any, required ...string) map[string]any {
	o := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

var agentProp = map[string]any{
	"type":        "string",
	"description": "The agent's session name or id, as list_agents shows it. A unique prefix also works.",
}

func annotations(title string, readOnly, destructive, idempotent bool) map[string]any {
	return map[string]any{
		"title":           title,
		"readOnlyHint":    readOnly,
		"destructiveHint": destructive,
		"idempotentHint":  idempotent,
		"openWorldHint":   false,
	}
}

func toolList() []tool { return tools }

// acts reports whether a tool changes anything (anything not marked
// read-only). Such calls are ordered; see Server.barrier.
func (t tool) acts() bool {
	ro, _ := t.Annotations["readOnlyHint"].(bool)
	return !ro
}

func toolByName(name string) (tool, bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return tool{}, false
}

var tools []tool

func init() {
	conds := make([]any, 0, 5)
	for _, c := range agentapi.Conditions() {
		conds = append(conds, string(c))
	}
	tools = []tool{
		{
			Name:  "list_agents",
			Title: "List agents",
			Description: "List every coding agent hv is running, with its state. state is one of: working (busy, leave it alone), " +
				"needs_input or limit_reached (blocked: waiting on you), idle or done (finished its turn, ready for a new task), " +
				"exited (its process ended: exitCode 0 means it finished cleanly, any other code or an exitReason such as " +
				"\"signal: killed\" means it failed), unknown (no rule could read its screen). bucket groups these as waiting, finished, " +
				"working, exited, unknown; why explains the reading. Read-only.",
			InputSchema: obj(map[string]any{}),
			Annotations: annotations("List agents", true, false, true),
			run:         runList,
		},
		{
			Name:  "list_chats",
			Title: "List every agent chat and what it used",
			Description: "List every agent chat on this machine, including ones running in windows hv did not start, with its state " +
				"and what it has used. inHv says whether the other tools can act on it: a chat with inHv=false can be watched but " +
				"not read, typed into or stopped. usage.tokens are exact, from the chat's own transcript, subagents included " +
				"(cacheRead is the conversation being re-read and is usually by far the largest and cheapest); usage.recentTokens is " +
				"new tokens in the last 5 minutes. usage.repeats is set when the chat's latest tool calls are the same call " +
				"many times in a row, which often means it is stuck. Heaviest first. Read-only.",
			InputSchema: obj(map[string]any{}),
			Annotations: annotations("List every agent chat and what it used", true, false, true),
			run:         runChats,
		},
		{
			Name:        "agent_status",
			Title:       "Agent status",
			Description: "Get one agent's current state (same fields as list_agents). Read-only. To block until a state changes, use wait_for_agent instead of calling this in a loop.",
			InputSchema: obj(map[string]any{"agent": agentProp}, "agent"),
			Annotations: annotations("Agent status", true, false, true),
			run:         runStatus,
		},
		{
			Name:  "peek_agent",
			Title: "Read an agent's screen",
			Description: "Read what is on an agent's terminal screen right now, as plain text, without disturbing it. Use it to see " +
				"what a blocked agent is asking (a permission prompt, a question) or what a finished agent reported. When a " +
				"prompt is recognised, its kind, text and numbered options are returned too. With grep, returns only the lines of the " +
				"screen and its history that match, numbered from the top of the screen (negative numbers are history). Read-only.",
			InputSchema: obj(map[string]any{
				"agent":      agentProp,
				"lines":      map[string]any{"type": "integer", "minimum": 0, "description": "Return only the last N lines (0 or omitted: the whole screen)."},
				"scrollback": map[string]any{"type": "integer", "minimum": 0, "description": "Also include up to N lines of history above the screen. With grep: how much history to search (default 10000)."},
				"grep":       map[string]any{"type": "string", "description": "Search the screen and its history for this text instead of returning the screen. Smart case: any capital letter makes it exact."},
				"regex":      map[string]any{"type": "boolean", "description": "grep is a regular expression (Go RE2 syntax), not literal text."},
			}, "agent"),
			Annotations: annotations("Read an agent's screen", true, false, true),
			run:         runPeek,
		},
		{
			Name:  "send_to_agent",
			Title: "Type into a live agent",
			Description: "ACTS ON A LIVE AGENT: types text into the agent's input box as one paste and presses Enter, as if a human " +
				"typed it — a new task, a follow-up, or an answer to a question it asked in words. Multi-line text is fine. " +
				"It REFUSES and types nothing unless the agent is idle at an empty prompt (state idle/done), because typing " +
				"into a working agent interrupts it and typing into a permission prompt could approve something nobody read. " +
				"force=true overrides that check: only use it after peek_agent, when you are sure what the keystrokes will do. " +
				"To answer a numbered menu peek_agent showed (a permission prompt), send just the option number with " +
				"force=true: hv presses that option's key instead of pasting (answered=true), and refuses a number the menu " +
				"does not offer. " +
				"A menu with no numbers (Claude Code's folder-trust dialog) is answered with option instead of text: the " +
				"option's exact label as peek_agent shows it; hv moves the menu's cursor there, checks it arrived, and presses " +
				"Enter. Trusting a folder lets the agent run code from it: only choose that for a folder you were asked to work in. " +
				"queue=true holds the text for a busy agent instead of refusing; list_queued shows it, cancel_queued takes it back. " +
				"After a submit it waits briefly to see the agent start working (stateAfter), so a following wait_for_agent " +
				"for idle waits for the END of this new turn.",
			InputSchema: obj(map[string]any{
				"agent":  agentProp,
				"text":   map[string]any{"type": "string", "description": "What to type. Control characters other than newline and tab are refused. Required unless option is given."},
				"submit": map[string]any{"type": "boolean", "default": true, "description": "Press the submit key after the text (default true). false leaves the text in the input box."},
				"force":  map[string]any{"type": "boolean", "default": false, "description": "Type even if the agent is not at rest. Dangerous; see the description."},
				"option": map[string]any{"type": "string", "description": "Instead of text: answer the menu on the agent's screen with the option of exactly this label. Nothing is typed if the menu has no such option."},
				"queue":  map[string]any{"type": "boolean", "default": false, "description": "If the agent is not at rest, hold the text (queued=true, queueId) and let hv deliver it once, as one paste and Enter, the first time the agent is at rest with an empty input box. Sent at once if it is already at rest and nothing is held for it. Not with force or submit=false."},
			}, "agent"),
			Annotations: annotations("Type into a live agent", false, true, false),
			run:         runSend,
		},
		{
			Name:  "list_queued",
			Title: "List queued messages",
			Description: "List the messages send_to_agent with queue=true is holding for agents that were not at rest, and what " +
				"became of recent ones (delivered, cancelled, undelivered because the agent exited, abandoned because hv stopped " +
				"mid-delivery — a queued message is never sent twice). agent narrows it to one agent; omitted, every queue is " +
				"listed, including those of sessions that are gone. Read-only.",
			InputSchema: obj(map[string]any{"agent": agentProp}),
			Annotations: annotations("List queued messages", true, false, true),
			run:         runListQueued,
		},
		{
			Name:  "cancel_queued",
			Title: "Cancel a queued message",
			Description: "Take back a message send_to_agent with queue=true is holding: id is its queueId, or \"all\" for every held " +
				"message for that agent. A message already being typed cannot be cancelled. Types nothing into the agent.",
			InputSchema: obj(map[string]any{
				"agent": agentProp,
				"id":    map[string]any{"type": "string", "description": "The queueId send_to_agent returned, or all."},
			}, "agent", "id"),
			Annotations: annotations("Cancel a queued message", false, false, true),
			run:         runCancelQueued,
		},
		{
			Name:  "wait_for_agent",
			Title: "Wait for an agent",
			Description: "Sleep until an agent reaches a state, then return which one and why. Use this instead of polling. " +
				"for: stopped (default: no longer working — waiting, finished or exited), waiting (blocked on a human), " +
				"idle (finished its turn), done (process exited or session gone), any-change (state changed at all), " +
				"needs_input or limit_reached (exactly that state). " +
				"agents: the agents to watch; omit to watch every agent, including ones started later. If the condition already " +
				"holds it returns at once, unless edge=true (then it waits for the next time). Returns timedOut=true " +
				"(not an error) after timeout_seconds; call it again to keep waiting.",
			InputSchema: obj(map[string]any{
				"agents":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Agent names or ids to watch. Omit or [] for all agents."},
				"for":              map[string]any{"type": "string", "enum": conds, "default": string(agentapi.ForStopped)},
				"timeout_seconds":  map[string]any{"type": "number", "minimum": 0, "maximum": maxWaitSeconds, "default": defaultWaitSeconds, "description": fmt.Sprintf("Give up after this many seconds (default %d, max %d).", defaultWaitSeconds, maxWaitSeconds)},
				"edge":             map[string]any{"type": "boolean", "default": false, "description": "Ignore agents already in the state when the wait starts."},
				"settle_seconds":   map[string]any{"type": "number", "minimum": 0, "default": 0, "description": "The state must hold this long before it counts."},
				"interval_seconds": map[string]any{"type": "number", "minimum": 0.05, "default": 0.5, "description": "How often to look."},
			}),
			Annotations: annotations("Wait for an agent", true, false, true),
			run:         runWait,
		},
		{
			Name:  "start_agent",
			Title: "Start an agent",
			Description: "Start a new coding agent (hv's configured agent command, usually Claude Code) in a project directory, in a " +
				"background pane that keeps running after this conversation ends. With prompt, the prompt is typed in as its " +
				"first task once the agent is ready; if the agent first stops on a question (for example a folder-trust " +
				"dialog), promptSent is false and promptError says why — peek_agent shows the question. Starts the hv daemon " +
				"if it is not running.",
			InputSchema: obj(map[string]any{
				"dir":    map[string]any{"type": "string", "description": "Absolute path of the project directory to work in."},
				"prompt": map[string]any{"type": "string", "description": "Optional first task to give the agent."},
				"name":   map[string]any{"type": "string", "description": "Optional session name (default: the directory's name). Names need not be unique; ids are."},
				"worktree": map[string]any{"type": "string", "description": "Optional: start the agent in a new git worktree of " +
					"the repository dir is in, on a new branch hv/<name>, so it cannot edit files another agent is editing. \"auto\" picks a " +
					"free name from the session name; any other value is the name, and an existing branch or directory of that name is an error. " +
					"The worktree is kept when the agent stops; remove_worktree removes it."},
			}, "dir"),
			Annotations: annotations("Start an agent", false, false, false),
			run:         runStart,
		},
		{
			Name:  "stop_agent",
			Title: "Stop a live agent",
			Description: "ACTS ON A LIVE AGENT: ends the agent's session and kills its process, discarding whatever it was in the " +
				"middle of. There is no undo. Use it only for an agent you started or were asked to stop.",
			InputSchema: obj(map[string]any{
				"agent": agentProp,
				"force": map[string]any{"type": "boolean", "default": false, "description": "Kill without asking the process to exit first."},
			}, "agent"),
			Annotations: annotations("Stop a live agent", false, true, true),
			run:         runStop,
		},
		{
			Name:  "list_worktrees",
			Title: "List hv's worktrees",
			Description: "List the git worktrees hv made (start_agent with worktree, or `hv new -worktree`) in the repository dir is " +
				"in: name, branch, path, who made them (user or overseer), what removing each would lose, and the agents working in it.",
			InputSchema: obj(map[string]any{
				"dir": map[string]any{"type": "string", "description": "Absolute path of the repository, or any directory in it."},
			}, "dir"),
			Annotations: annotations("List hv's worktrees", true, false, true),
			run:         runListWorktrees,
		},
		{
			Name:  "remove_worktree",
			Title: "Remove a worktree",
			Description: "Remove a git worktree hv made, and its hv/<name> branch when no commit on it would be lost. Refuses while an " +
				"agent is working in it, and refuses when it has uncommitted changes or commits on no other branch unless force is " +
				"true (uncommitted changes are then LOST; the branch is kept). Never touches a worktree hv did not make.",
			InputSchema: obj(map[string]any{
				"dir":   map[string]any{"type": "string", "description": "Absolute path of the repository, or any directory in it."},
				"name":  map[string]any{"type": "string", "description": "The worktree's name, as list_worktrees gives it."},
				"force": map[string]any{"type": "boolean", "default": false, "description": "Remove even if uncommitted changes are lost."},
			}, "dir", "name"),
			Annotations: annotations("Remove a worktree", false, true, false),
			run:         runRemoveWorktree,
		},
		{
			Name:  "start_recording",
			Title: "Record an agent's pane",
			Description: "Record everything an agent's pane prints to an asciicast v2 file (plays in `hv replay` and asciinema), in " +
				"the hv daemon, until stop_recording or the agent exits. The file holds everything the agent prints, SECRETS " +
				"INCLUDED; it is readable only by the user. Without path it goes to hv's recordings directory, and the result " +
				"says where. Types nothing into the agent.",
			InputSchema: obj(map[string]any{
				"agent": agentProp,
				"path":  map[string]any{"type": "string", "description": "Optional absolute path of a new .cast file. An existing file is never overwritten."},
			}, "agent"),
			Annotations: annotations("Record an agent's pane", false, false, false),
			run:         runStartRecording,
		},
		{
			Name:        "stop_recording",
			Title:       "Stop recording an agent's pane",
			Description: "Stop recording an agent's pane (start_recording) and return the file's path, size and any gaps (places output came faster than it could be written, marked in the file).",
			InputSchema: obj(map[string]any{"agent": agentProp}, "agent"),
			Annotations: annotations("Stop recording an agent's pane", false, false, true),
			run:         runStopRecording,
		},
	}
}

// decode reads a tool's arguments strictly: an unknown field is an error the
// model can read and fix, rather than a silently ignored typo.
func decode(args json.RawMessage, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(args)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad arguments: %w", err)
	}
	return nil
}

// open connects for one call. A missing daemon is reported in words a model can
// act on.
func (s *Server) open(ctx context.Context, start bool) (*agentapi.API, func(), error) {
	if s.Open == nil {
		return nil, func() {}, errors.New("no daemon opener configured")
	}
	api, release, err := s.Open(ctx, start)
	if release == nil {
		release = func() {}
	}
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			return nil, release, fmt.Errorf("the hv daemon is not running, so there are no agents (start_agent starts it): %w", err)
		}
		return nil, release, err
	}
	return api, release, nil
}

func jsonResult(v any, summary string) toolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errorResult(err)
	}
	text := string(b)
	if summary != "" {
		text = summary + "\n\n" + text
	}
	return toolResult{Content: []content{{Type: "text", Text: text}}, StructuredContent: v}
}

type agentsDoc struct {
	Schema int              `json:"schema"`
	Daemon bool             `json:"daemon"`
	Agents []agentapi.Agent `json:"agents"`
}

func runList(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	if err := decode(args, &struct{}{}); err != nil {
		return errorResult(err)
	}
	doc := agentsDoc{Schema: agentapi.Schema, Agents: []agentapi.Agent{}}
	api, release, err := s.Open(ctx, false)
	if release != nil {
		defer release()
	}
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			return jsonResult(doc, "The hv daemon is not running: no agents.")
		}
		return errorResult(err)
	}
	doc.Daemon = true
	if doc.Agents, err = api.List(ctx); err != nil {
		return errorResult(err)
	}
	return jsonResult(doc, fmt.Sprintf("%d agent(s).", len(doc.Agents)))
}

func runChats(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	if err := decode(args, &struct{}{}); err != nil {
		return errorResult(err)
	}
	if s.Chats == nil {
		return errorResult(errors.New("this server cannot list chats outside hv"))
	}
	doc, n, err := s.Chats(ctx)
	if err != nil {
		return errorResult(err)
	}
	return jsonResult(doc, fmt.Sprintf("%d chat(s).", n))
}

func runStatus(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	var a struct {
		Agent string `json:"agent"`
	}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	ag, err := api.Status(ctx, a.Agent)
	if err != nil {
		return errorResult(err)
	}
	return jsonResult(map[string]any{"schema": agentapi.Schema, "agent": ag},
		fmt.Sprintf("%s is %s: %s", ag.Name, ag.State, ag.Why))
}

func runPeek(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	var a struct {
		Agent      string `json:"agent"`
		Lines      int    `json:"lines"`
		Scrollback int    `json:"scrollback"`
		Grep       string `json:"grep"`
		Regex      bool   `json:"regex"`
	}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	if a.Lines < 0 || a.Scrollback < 0 {
		return errorResult(errors.New("lines and scrollback cannot be negative"))
	}
	if a.Regex && a.Grep == "" {
		return errorResult(errors.New("regex needs grep"))
	}
	if a.Grep != "" {
		if _, err := agentapi.GrepQuery(a.Grep, a.Regex); err != nil {
			return errorResult(fmt.Errorf("grep: %w", err))
		}
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	scr, err := api.Peek(ctx, a.Agent, agentapi.PeekOptions{Lines: a.Lines, Scrollback: a.Scrollback, Grep: a.Grep, Regex: a.Regex})
	if err != nil {
		return errorResult(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s) is %s: %s\n", scr.Agent.Name, scr.Agent.ID, scr.Agent.State, scr.Agent.Why)
	if scr.Prompt != nil {
		fmt.Fprintf(&b, "It is asking (%s): %s\n", scr.Prompt.Kind, scr.Prompt.Text)
		for _, o := range scr.Prompt.Options {
			fmt.Fprintf(&b, "  %d. %s\n", o.Number, o.Label)
		}
	}
	if g := scr.Grep; g != nil {
		fmt.Fprintf(&b, "%d match(es) for %q in %d lines (line 0 is the top of the screen; negative is history)", len(g.Matches), g.Pattern, g.Searched)
		if g.Capped {
			fmt.Fprintf(&b, "; stopped at %d", agentapi.GrepMax)
		}
		b.WriteString("\n")
		for _, m := range g.Matches {
			fmt.Fprintf(&b, "%d: %s\n", m.Line, m.Text)
		}
		return toolResult{Content: []content{{Type: "text", Text: b.String()}}, StructuredContent: scr}
	}
	b.WriteString("----- screen -----\n")
	for _, l := range append(append([]string{}, scr.Scrollback...), scr.Lines...) {
		b.WriteString(l + "\n")
	}
	b.WriteString("------------------")
	return toolResult{Content: []content{{Type: "text", Text: b.String()}}, StructuredContent: scr}
}

func runSend(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	a := struct {
		Agent  string `json:"agent"`
		Text   string `json:"text"`
		Submit *bool  `json:"submit"`
		Force  bool   `json:"force"`
		Option string `json:"option"`
		Queue  bool   `json:"queue"`
	}{}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	if a.Option != "" && (a.Text != "" || a.Force || a.Submit != nil || a.Queue) {
		return errorResult(errors.New("option answers a menu on its own: give it without text, force or submit"))
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	if a.Option != "" {
		res, err := api.Choose(ctx, a.Agent, a.Option, agentapi.SendOptions{Confirm: 3 * time.Second})
		if err != nil {
			return errorResult(err)
		}
		summary := fmt.Sprintf("Answered %s's menu with %q by pressing %s (it was %s).", res.Agent.Name, a.Option, strings.Join(res.Keys, " "), res.Agent.State)
		if res.StateAfter != "" {
			summary += " It is now " + res.StateAfter + "."
		}
		return jsonResult(res, summary)
	}
	noSubmit := a.Submit != nil && !*a.Submit
	res, err := api.Send(ctx, a.Agent, a.Text, agentapi.SendOptions{NoSubmit: noSubmit, Force: a.Force, Confirm: 3 * time.Second, Queue: a.Queue})
	if err != nil {
		return errorResult(err)
	}
	if res.Queued {
		return jsonResult(res, fmt.Sprintf("Held for %s (it is %s) as %s; %d held. hv types it once, when the agent is at rest with an empty input box.",
			res.Agent.Name, res.Agent.State, res.QueueID, res.Pending))
	}
	summary := fmt.Sprintf("Typed %d bytes into %s (it was %s).", res.Bytes, res.Agent.Name, res.Agent.State)
	if res.Answered {
		summary = fmt.Sprintf("Answered %s's menu by pressing %s (it was %s).", res.Agent.Name, strings.Join(res.Keys, " "), res.Agent.State)
	}
	if res.StateAfter != "" {
		summary += " It is now " + res.StateAfter + "."
	}
	return jsonResult(res, summary)
}

func runListQueued(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	var a struct {
		Agent string `json:"agent"`
	}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	var refs []string
	if a.Agent != "" {
		refs = []string{a.Agent}
	}
	doc, err := api.Queued(ctx, refs)
	if err != nil && (len(refs) > 0 || len(doc.Queues) == 0) {
		return errorResult(err)
	}
	held := 0
	for _, q := range doc.Queues {
		held += len(q.Pending)
	}
	return jsonResult(doc, fmt.Sprintf("%d message(s) held across %d queue(s).", held, len(doc.Queues)))
}

func runCancelQueued(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	var a struct {
		Agent string `json:"agent"`
		ID    string `json:"id"`
	}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	got, err := api.CancelQueued(ctx, a.Agent, a.ID)
	if err != nil {
		return errorResult(err)
	}
	if got == nil {
		got = []respond.Item{}
	}
	return jsonResult(map[string]any{"schema": agentapi.Schema, "cancelled": got}, fmt.Sprintf("Cancelled %d held message(s).", len(got)))
}

func runWait(ctx context.Context, s *Server, args json.RawMessage, progress func(string)) toolResult {
	a := struct {
		Agents   []string `json:"agents"`
		For      string   `json:"for"`
		Timeout  *float64 `json:"timeout_seconds"`
		Edge     bool     `json:"edge"`
		SettleS  float64  `json:"settle_seconds"`
		Interval float64  `json:"interval_seconds"`
	}{}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	cond, err := agentapi.ParseCondition(a.For)
	if err != nil {
		return errorResult(err)
	}
	timeout := float64(defaultWaitSeconds)
	if a.Timeout != nil {
		timeout = *a.Timeout
	}
	if timeout <= 0 || timeout > maxWaitSeconds {
		timeout = maxWaitSeconds
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}

	// A progress notification every few seconds keeps a client that asked
	// for progress from timing the call out while it is legitimately asleep.
	done := make(chan struct{})
	defer close(done)
	if progress != nil {
		go func() {
			t := time.NewTicker(progressEvery)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					progress("still waiting for " + string(cond))
				}
			}
		}()
	}

	interval := 500 * time.Millisecond
	if a.Interval > 0 {
		interval = time.Duration(a.Interval * float64(time.Second))
	}
	res, err := api.Wait(ctx, agentapi.WaitOptions{
		Refs: a.Agents, For: cond, Edge: a.Edge, Interval: interval,
		Timeout: time.Duration(timeout * float64(time.Second)),
		Settle:  time.Duration(a.SettleS * float64(time.Second)),
	})
	if err != nil && !res.TimedOut {
		return errorResult(err)
	}
	if res.TimedOut {
		return jsonResult(res, fmt.Sprintf("Timed out after %.0fs: no agent reached %s. Call again to keep waiting.", timeout, cond))
	}
	return jsonResult(res, fmt.Sprintf("%s is %s: %s", res.Agent.Name, res.Agent.State, res.Agent.Why))
}

func runStart(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	a := struct {
		Dir      string          `json:"dir"`
		Prompt   string          `json:"prompt"`
		Name     string          `json:"name"`
		Worktree json.RawMessage `json:"worktree"`
	}{}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	wt, err := s.worktreeOption(a.Worktree)
	if err != nil {
		return errorResult(err)
	}
	api, release, err := s.open(ctx, true)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	res, err := api.Start(ctx, agentapi.StartOptions{Dir: a.Dir, Name: a.Name, Prompt: a.Prompt, Worktree: wt})
	if err != nil {
		return errorResult(err)
	}
	if s.Started != nil {
		if err := s.Started(res.Agent); err != nil {
			s.logf("recording %s: %v", res.Agent.ID, err)
		}
	}
	summary := fmt.Sprintf("Started %s (%s) in %s.", res.Agent.Name, res.Agent.ID, res.Agent.CWD)
	if w := res.Agent.Worktree; w != nil {
		summary += fmt.Sprintf(" It works in worktree %s on branch %s.", w.Name, w.Branch)
	}
	switch {
	case res.PromptSent:
		summary += " The prompt was sent."
	case res.PromptError != "":
		summary += " The prompt was NOT sent: " + res.PromptError
	}
	return jsonResult(res, summary)
}

func runStop(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	a := struct {
		Agent string `json:"agent"`
		Force bool   `json:"force"`
	}{}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	ag, err := api.Stop(ctx, a.Agent, a.Force)
	if err != nil {
		return errorResult(err)
	}
	return jsonResult(map[string]any{"schema": agentapi.Schema, "stopped": true, "agent": ag}, "Stopped "+ag.Name+".")
}

func runStartRecording(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	a := struct {
		Agent string `json:"agent"`
		Path  string `json:"path"`
	}{}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	rec, err := api.StartRecording(ctx, a.Agent, a.Path)
	if err != nil {
		return errorResult(err)
	}
	return jsonResult(rec, "Recording "+rec.Agent+" to "+rec.Recording.Path+". The file holds everything it prints, secrets included.")
}

func runStopRecording(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	a := struct {
		Agent string `json:"agent"`
	}{}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	api, release, err := s.open(ctx, false)
	defer release()
	if err != nil {
		return errorResult(err)
	}
	rec, err := api.StopRecording(ctx, a.Agent)
	if err != nil {
		return errorResult(err)
	}
	return jsonResult(rec, fmt.Sprintf("Stopped recording %s: %s (%d bytes, %d gaps).", rec.Agent, rec.Recording.Path, rec.Recording.Bytes, rec.Recording.Gaps))
}

// worktreeOption reads start_agent's worktree argument: absent, empty or
// false is none; "auto" (or true) a name hv picks; any other string that name.
// The schema says string only, because some MCP clients reject a schema whose
// type is a list; true and false are still read for clients that send them.
func (s *Server) worktreeOption(raw json.RawMessage) (*worktree.CreateOptions, error) {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "false" {
		return nil, nil
	}
	o := &worktree.CreateOptions{By: s.worktreeBy()}
	if string(raw) == "true" {
		return o, nil
	}
	if err := json.Unmarshal(raw, &o.Name); err != nil {
		return nil, fmt.Errorf("bad arguments: worktree must be \"auto\" or a name")
	}
	switch o.Name {
	case "":
		return nil, nil
	case "auto", "true":
		o.Name = ""
		return o, nil
	case "false":
		return nil, nil
	}
	if o.Name != "" {
		if err := worktree.ValidName(o.Name); err != nil {
			return nil, fmt.Errorf("bad arguments: %w", err)
		}
	}
	return o, nil
}

func (s *Server) worktreeBy() string {
	if s.WorktreeBy != "" {
		return s.WorktreeBy
	}
	return worktree.ByUser
}

type worktreeDoc struct {
	worktree.Worktree
	Changes      *worktree.Changes `json:"changes,omitempty"`
	ChangesError string            `json:"changesError,omitempty"`
	Agents       []string          `json:"agents"`
}

// agentsIn is the live agents whose directory is in worktree w. With no
// daemon there are none.
func (s *Server) agentsIn(ctx context.Context, w worktree.Worktree) ([]string, error) {
	api, release, err := s.Open(ctx, false)
	if release != nil {
		defer release()
	}
	if errors.Is(err, daemon.ErrNotRunning) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	list, err := api.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, ag := range list {
		if !ag.Exited && ag.Worktree != nil && ag.Worktree.Path == w.Path {
			out = append(out, ag.Name)
		}
	}
	return out, nil
}

func runListWorktrees(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	var a struct {
		Dir string `json:"dir"`
	}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	list, err := worktree.List(ctx, a.Dir)
	if err != nil {
		return errorResult(err)
	}
	docs := make([]worktreeDoc, 0, len(list))
	for _, w := range list {
		d := worktreeDoc{Worktree: w, Agents: []string{}}
		if c, err := worktree.Check(ctx, w); err == nil {
			d.Changes = &c
		} else {
			d.ChangesError = err.Error()
		}
		if names, err := s.agentsIn(ctx, w); err == nil {
			d.Agents = names
		}
		docs = append(docs, d)
	}
	return jsonResult(map[string]any{"schema": agentapi.Schema, "worktrees": docs}, fmt.Sprintf("%d worktree(s) made by hv.", len(docs)))
}

func runRemoveWorktree(ctx context.Context, s *Server, args json.RawMessage, _ func(string)) toolResult {
	var a struct {
		Dir   string `json:"dir"`
		Name  string `json:"name"`
		Force bool   `json:"force"`
	}
	if err := decode(args, &a); err != nil {
		return errorResult(err)
	}
	w, err := worktree.Find(ctx, a.Dir, a.Name)
	if err != nil {
		return errorResult(err)
	}
	agents, err := s.agentsIn(ctx, w)
	if err != nil {
		return errorResult(fmt.Errorf("cannot tell whether an agent works in %s, so it was left alone: %w", w.Path, err))
	}
	if len(agents) > 0 {
		return errorResult(fmt.Errorf("refused: %s is in use by %s; stop that agent first", w.Name, strings.Join(agents, ", ")))
	}
	opts := worktree.RemoveOptions{Force: a.Force}
	if s.WorktreeBy == worktree.ByOverseer {
		opts.OnlyBy = worktree.ByOverseer
	}
	r, err := worktree.Remove(ctx, a.Dir, a.Name, opts)
	if err != nil {
		return errorResult(err)
	}
	summary := fmt.Sprintf("Removed %s (%s).", r.Worktree.Path, r.Changes)
	if r.BranchKept != "" {
		summary += " Its branch was kept: " + r.BranchKept
	}
	return jsonResult(map[string]any{"schema": agentapi.Schema, "removed": r}, summary)
}
