package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/Dukotah/hv/internal/fleet"
	"tuios.dev/harness"
)

// HarnessClaudeCode is the harness name fleet uses for Claude Code sessions.
// It must match what HarnessSource reports, or Merge enriches nothing.
const HarnessClaudeCode = "claude-code"

// ReadLimit caps how much of stdin a hook will read. The payload is a handful
// of fields plus a message (verified against the installed CLI: session_id,
// transcript_path, cwd, scratchpad_dir, prompt_id, permission_mode, agent_id,
// agent_type, plus per-event fields), so a megabyte is already absurd; the cap
// is there so a wedged writer cannot make the hook read forever.
const ReadLimit = 1 << 20

// payload is the subset of a Claude Code hook payload that says something
// about state. Every field is optional on purpose: this struct is parsed from
// JSON hv did not write, by a build that may be older than the CLI firing it,
// and a field that moved must cost us one unknown state, not an error.
type payload struct {
	HookEventName string `json:"hook_event_name"`

	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	CWD            string `json:"cwd"`
	AgentID        string `json:"agent_id"`
	AgentType      string `json:"agent_type"`
	PermissionMode string `json:"permission_mode"`

	// Notification
	Message          string `json:"message"`
	Title            string `json:"title"`
	NotificationType string `json:"notification_type"`

	// Stop / SubagentStop
	LastAssistantMessage string `json:"last_assistant_message"`
	StopHookActive       bool   `json:"stop_hook_active"`

	// PreToolUse / PostToolUse / PermissionRequest
	ToolName string `json:"tool_name"`

	// SessionStart / SessionEnd / ConfigChange
	Source string `json:"source"`
	Reason string `json:"reason"`

	// UserPromptSubmit
	Prompt string `json:"prompt"`

	// TeammateIdle
	TeammateName string `json:"teammate_name"`
}

// Handle records what one hook invocation says about its session.
//
// harness names the agent ("claude-code"); event is the hook event name, and
// may be empty, in which case the payload's own hook_event_name is used;
// payload is the raw JSON Claude Code wrote to the hook's stdin; dir is the
// state directory, "" meaning DefaultDir().
//
// It is deliberately forgiving. A malformed payload, an empty payload, an
// unknown event or a payload with no session id all return nil WITHOUT writing
// anything: the caller exits 0, and the only cost is that hv keeps the state it
// already had. The alternative — a non-zero exit from a hook — can block the
// user's tool call or end their turn, which is a far worse failure than a
// missing Inbox row.
//
// The error return is for the one failure worth reporting: the state file
// could not be written. Even then the caller still exits 0; see cmd wiring.
func Handle(harnessName, event string, data []byte, dir string) error {
	var p payload
	if len(data) > 0 {
		// A parse failure is not fatal: the event name may have come in on the
		// command line, which is enough to record "working" or "at rest".
		_ = json.Unmarshal(data, &p)
	}

	ev := strings.TrimSpace(event)
	if ev == "" {
		ev = strings.TrimSpace(p.HookEventName)
	}
	if ev == "" || !plausibleEvent(ev) {
		return nil
	}
	if strings.TrimSpace(p.SessionID) == "" {
		// Nothing to key the file on, so nothing can ever match or prune it.
		return nil
	}

	if harnessName == "" {
		harnessName = HarnessClaudeCode
	}

	cls := classify(ev, p)
	e := Entry{
		SessionID:  strings.TrimSpace(p.SessionID),
		AgentID:    p.AgentID,
		AgentType:  p.AgentType,
		Harness:    harnessName,
		CWD:        p.CWD,
		Transcript: p.TranscriptPath,
		State:      cls.state,
		Reason:     cls.reason,
		Event:      ev,
		PromptKind: cls.promptKind,

		NotificationType: clean(p.NotificationType, 40),
		Ended:            cls.ended,
		At:               time.Now(),
	}
	e.PID, e.StartTicks = agentProcess()

	store := &Store{Dir: dir}
	if err := store.Write(e); err != nil {
		return fmt.Errorf("hook %s for session %s: %w", ev, shortID(e.SessionID), err)
	}
	return nil
}

// HandleStdin reads a payload from r, capped at ReadLimit, and hands it to
// Handle. A read error is not fatal: the event name alone is still worth
// recording, so the bytes read so far are used.
func HandleStdin(harnessName, event string, r io.Reader, dir string) error {
	var data []byte
	if r != nil {
		data, _ = io.ReadAll(io.LimitReader(r, ReadLimit))
	}
	return Handle(harnessName, event, data, dir)
}

// plausibleEvent rejects anything that does not look like a hook event name,
// so a mangled argv cannot write a file full of shell noise. Claude Code's
// event names are CamelCase identifiers; this check deliberately does NOT
// require membership in a known list, because an event hv has never heard of
// is still worth recording as unknown-with-a-name (that is how a Claude Code
// release that adds an event shows up as a visible gap rather than silence).
func plausibleEvent(ev string) bool {
	if len(ev) > 64 {
		return false
	}
	for _, r := range ev {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

type classification struct {
	state      fleet.State
	reason     string
	promptKind string
	ended      bool
}

// Known Claude Code hook events, as the installed CLI lists them. Only the
// ones hv maps to a state are named here; the rest fall through to unknown.
const (
	EventSessionStart      = "SessionStart"
	EventSessionEnd        = "SessionEnd"
	EventUserPromptSubmit  = "UserPromptSubmit"
	EventPreToolUse        = "PreToolUse"
	EventPostToolUse       = "PostToolUse"
	EventStop              = "Stop"
	EventSubagentStop      = "SubagentStop"
	EventSubagentStart     = "SubagentStart"
	EventNotification      = "Notification"
	EventPermissionRequest = "PermissionRequest"
	EventElicitation       = "Elicitation"
	EventTeammateIdle      = "TeammateIdle"
	EventPreCompact        = "PreCompact"
	EventPostCompact       = "PostCompact"
)

// needsInputNotifications are the notification_type values that mean the agent
// has stopped and the human has to do something. Taken from the installed
// CLI's own list of notification types: permission_prompt, worker_permission_-
// prompt, agent_needs_input, elicitation_dialog, elicitation_url_dialog are
// the asking ones; idle_prompt is not (see idleNotifications); the rest of
// that list
// (auth_success, agent_completed, push_notification, plugin_notification,
// computer_use_enter/exit, quota_auto_resume_*, model_refusal_fallback,
// auth_storage_failure) are news, not questions.
//
// Anything NOT in this map is recorded as unknown with the raw type in the
// reason. That is the conservative rule from docs/ROADMAP.md: a wrong
// needs_input trains the owner to ignore the Inbox, which costs more than a
// missed one.
var needsInputNotifications = map[string]string{
	"permission_prompt":        "the agent is asking permission to use a tool",
	"worker_permission_prompt": "a worker agent is asking permission to use a tool",
	"agent_needs_input":        "an agent reports that it needs input",
	"elicitation_dialog":       "an MCP server is asking the human a question",
	"elicitation_url_dialog":   "an MCP server is asking the human to open a URL",
}

// idleNotifications are the notification types that mean work finished without
// a question attached.
//
// idle_prompt is here and not above: Claude Code sends it a minute after
// EVERY turn ends ("Claude is waiting for your input"), whether or not anything
// was asked. Read as needs_input it moved each finished agent from "ready for
// you" to "waiting on you" after sixty seconds and notified for it, which is
// the false alarm the conservative rule exists to prevent. It says only that
// the agent is still at rest, which Stop already said.
var idleNotifications = map[string]string{
	"idle_prompt":     "the agent is still at its prompt with its turn finished",
	"agent_completed": "an agent reports that it finished",
}

// classify maps one event to a state.
//
// The mapping is deliberately short. Three transitions carry the product:
// a prompt went in (working), the turn ended (idle), somebody is being asked
// (needs_input). Everything else is recorded with state unknown and the raw
// event in the reason, because fleet.Merge treats unknown as the ABSENCE of
// information — it never overwrites a real state — so an honest unknown is
// free, and a guess is not.
func classify(ev string, p payload) classification {
	switch ev {
	case EventUserPromptSubmit:
		return classification{
			state:  fleet.StateWorking,
			reason: reasonf(ev, "the human submitted a prompt, so the agent is working", p.Prompt),
		}
	case EventPreToolUse, EventPostToolUse:
		detail := "the agent is running tools"
		if p.ToolName != "" {
			detail = "the agent is running the " + clean(p.ToolName, 40) + " tool"
		}
		return classification{state: fleet.StateWorking, reason: reasonf(ev, detail, "")}
	case EventSubagentStart:
		return classification{state: fleet.StateWorking, reason: reasonf(ev, "the agent started a subagent", "")}
	case EventPreCompact, EventPostCompact:
		return classification{state: fleet.StateWorking, reason: reasonf(ev, "the agent is compacting its context", "")}

	case EventStop:
		detail := "the agent reached the end of its turn and has nothing further to say"
		if p.StopHookActive {
			detail = "the agent reached the end of a turn that a Stop hook had already continued once"
		}
		return classification{
			state:  fleet.StateIdle,
			reason: reasonf(ev, detail, p.LastAssistantMessage),
		}
	case EventSubagentStop:
		// A subagent finishing says nothing about whether the PARENT session
		// is at rest — the parent is still working, and will emit its own
		// Stop. Recording idle here would empty the Inbox mid-turn.
		return classification{
			state:  fleet.StateUnknown,
			reason: reasonf(ev, "a subagent finished, which says nothing about whether the session itself is at rest", p.LastAssistantMessage),
		}
	case EventTeammateIdle:
		detail := "a teammate agent went idle"
		if p.TeammateName != "" {
			detail = "teammate " + clean(p.TeammateName, 40) + " went idle"
		}
		return classification{state: fleet.StateIdle, reason: reasonf(ev, detail, "")}

	case EventPermissionRequest:
		detail := "the agent is asking the human for permission"
		if p.ToolName != "" {
			detail = "the agent is asking the human for permission to use " + clean(p.ToolName, 40)
		}
		return classification{
			state:      fleet.StateNeedsInput,
			reason:     reasonf(ev, detail, ""),
			promptKind: harness.PromptKindApproval,
		}
	case EventElicitation:
		return classification{
			state:      fleet.StateNeedsInput,
			reason:     reasonf(ev, "an MCP server is asking the human a question", p.Message),
			promptKind: promptKind(p.Message, harness.PromptKindQuestion),
		}

	case EventNotification:
		nt := strings.TrimSpace(p.NotificationType)
		text := firstNonEmpty(p.Message, p.Title)
		if detail, ok := needsInputNotifications[nt]; ok {
			return classification{
				state:      fleet.StateNeedsInput,
				reason:     reasonf(ev+"("+nt+")", detail, text),
				promptKind: promptKind(text, harness.PromptKindQuestion),
			}
		}
		if detail, ok := idleNotifications[nt]; ok {
			return classification{state: fleet.StateIdle, reason: reasonf(ev+"("+nt+")", detail, text)}
		}
		label := ev
		if nt != "" {
			label = ev + "(" + clean(nt, 40) + ")"
		}
		return classification{
			state:      fleet.StateUnknown,
			reason:     reasonf(label, "hv does not map this notification type to a state", text),
			promptKind: promptKind(text, ""),
		}

	case EventSessionStart:
		// A session that just started is up, but whether it is working or
		// sitting at an empty prompt is exactly what this event does not say.
		return classification{
			state:  fleet.StateUnknown,
			reason: reasonf(ev, "the session started, which does not say whether it is working or waiting", p.Source),
		}
	case EventSessionEnd:
		detail := "the session ended"
		if p.Reason != "" {
			detail = "the session ended (" + clean(p.Reason, 40) + ")"
		}
		return classification{state: fleet.StateDone, reason: reasonf(ev, detail, ""), ended: true}
	}

	return classification{
		state:  fleet.StateUnknown,
		reason: reasonf(ev, "hv does not map this hook event to a state", ""),
	}
}

// promptKind normalises a blocked prompt's kind into harness's vocabulary, so
// a hook-reported block and a screen-scraped one say the same word. harness
// owns the taxonomy (docs/ROADMAP.md: "do not write a classifier"); fallback
// is used only when the text says nothing.
func promptKind(text, fallback string) string {
	if k := harness.GuessPromptKind(text); k != "" {
		return k
	}
	return fallback
}

// reasonf builds the mandatory StateReason. It always names the hook event
// first, because that is the whole point: a reader must be able to tell
// hook-reported state from daemon-reported state at a glance, and trace a
// wrong state back to one event.
func reasonf(event, detail, text string) string {
	r := "hook " + event + ": " + detail
	if t := clean(text, 160); t != "" {
		r += ` — "` + t + `"`
	}
	return r
}

// clean makes payload text safe to put in a one-line reason: control
// characters out (a reason ends up in a TUI, and an escape sequence in it
// would be a rendering hole an agent's own output could drive), whitespace
// collapsed, length capped in RUNES so a cap never splits one.
func clean(s string, max int) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == ' ':
			space = true
		case unicode.IsControl(r), r == 0x7f, r >= 0x80 && r <= 0x9f, r == 0x2028, r == 0x2029:
			// dropped
		default:
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if max <= 0 {
		return out
	}
	rs := []rune(out)
	if len(rs) <= max {
		return out
	}
	return strings.TrimSpace(string(rs[:max])) + "…"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}
