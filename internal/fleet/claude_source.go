package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"time"
)

// ClaudeReason is the StateReason every session from the Claude Code daemon
// listing carries. It exists as a constant because the whole product rests on
// the caller knowing this source is coarse: `claude agents --json` reports busy
// or idle, and "idle" conflates "finished, nothing to say" with "stopped,
// waiting on the human". Only the second belongs in the Inbox, and this source
// cannot tell them apart, so anything downstream that treats this state as
// precise is a bug. HarnessSource is what refines it.
const ClaudeReason = "state from the Claude Code daemon listing (`claude agents --json`), which reports only busy/idle and cannot distinguish idle from needs_input"

// claudeWaitingReason is used instead when the listing does report waiting,
// which is the one state it names precisely enough to trust.
const claudeWaitingReason = "the Claude Code daemon listing reports this session as waiting"

// ClaudeSource lists every running Claude Code session on this machine by
// shelling out to `claude agents --json --all`, which needs no TTY and sees
// both daemon-hosted background sessions and interactive ones owned by other
// terminal windows.
//
// It is read-only and never blocks past the context. A failure returns whatever
// entries did parse together with the error: one broken source may never blank
// the fleet view.
type ClaudeSource struct {
	// Bin is the claude executable; "" means "claude" on PATH.
	Bin string
	// Run replaces the exec call, for tests. It must honour the context.
	Run func(ctx context.Context) ([]byte, error)
}

// NewClaudeSource returns a source using the claude binary on PATH.
func NewClaudeSource() *ClaudeSource { return &ClaudeSource{} }

// Name identifies this source in diagnostics.
func (s *ClaudeSource) Name() string { return "claude-agents" }

// Scan lists the sessions the Claude Code daemon knows about.
func (s *ClaudeSource) Scan(ctx context.Context) ([]Session, error) {
	out, err := s.run(ctx)
	if len(out) == 0 && errors.Is(err, exec.ErrNotFound) && s.Bin == "" {
		// No Claude Code on this machine is not a failure: somebody running
		// only Codex or Gemini under hv would otherwise carry a permanent
		// "claude: executable file not found" in the status bar. The process
		// scan still finds every agent; this listing just has none to add.
		return nil, nil
	}
	if len(out) == 0 {
		if err == nil {
			err = errors.New("claude agents --json --all produced no output")
		}
		return nil, err
	}
	sessions, perr := parseClaudeAgents(out)
	return sessions, errors.Join(err, perr)
}

func (s *ClaudeSource) run(ctx context.Context) ([]byte, error) {
	if s.Run != nil {
		return s.Run(ctx)
	}
	bin := s.Bin
	if bin == "" {
		bin = "claude"
	}
	cmd := exec.CommandContext(ctx, bin, "agents", "--json", "--all")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// Still hand back stdout: a non-zero exit with a usable array is worth
		// more than nothing, and the error says the listing is suspect.
		if stderr.Len() > 0 {
			err = fmt.Errorf("%s agents --json --all: %w: %s", bin, err, trimStderr(stderr.Bytes()))
		} else {
			err = fmt.Errorf("%s agents --json --all: %w", bin, err)
		}
		return stdout.Bytes(), err
	}
	return stdout.Bytes(), nil
}

func trimStderr(b []byte) string {
	const max = 400
	b = bytes.TrimSpace(b)
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}

// claudeAgent is one entry of `claude agents --json --all`.
//
// id and pid are pointers because which one is present is the whole signal:
// a background entry is daemon-hosted and has a short id, an interactive one
// has only the pid of somebody else's terminal process.
type claudeAgent struct {
	ID         *string `json:"id"`
	PID        *int    `json:"pid"`
	CWD        string  `json:"cwd"`
	Kind       string  `json:"kind"`
	StartedAt  int64   `json:"startedAt"` // epoch MILLISECONDS
	SessionID  string  `json:"sessionId"`
	Name       string  `json:"name"`
	Status     string  `json:"status"` // "busy" | "idle" | "waiting"
	State      string  `json:"state"`  // "done"
	WaitingFor string  `json:"waitingFor"`
}

// parseClaudeAgents maps the listing to Sessions. Entries it cannot place are
// skipped and reported; the rest are returned regardless.
func parseClaudeAgents(out []byte) ([]Session, error) {
	arr, ok := trimToJSONArray(out)
	if !ok {
		return nil, fmt.Errorf("claude agents: no JSON array in %d bytes of output", len(out))
	}
	// The array is split first and each entry decoded on its own, so one entry
	// whose field changed type (an "id" that became a number) costs that entry
	// and not the whole listing: decoding straight into []claudeAgent failed
	// on the first bad field and returned no sessions at all, which blanked
	// every background agent (invariant 3; found by FuzzParseClaudeAgents).
	var raws []json.RawMessage
	if err := json.Unmarshal(arr, &raws); err != nil {
		return nil, fmt.Errorf("claude agents: %w", err)
	}

	sessions := make([]Session, 0, len(raws))
	var errs []error
	for i, raw := range raws {
		var e claudeAgent
		if err := json.Unmarshal(raw, &e); err != nil {
			errs = append(errs, fmt.Errorf("entry %d: %w", i, err))
			continue
		}
		s, err := e.session()
		if err != nil {
			errs = append(errs, fmt.Errorf("entry %d: %w", i, err))
			continue
		}
		sessions = append(sessions, s)
	}
	return sessions, errors.Join(errs...)
}

func (e claudeAgent) session() (Session, error) {
	s := Session{
		SessionID: e.SessionID,
		Name:      e.Name,
		CWD:       e.CWD,
	}

	switch {
	case e.Kind == string(KindBackground) || (e.Kind == "" && e.ID != nil):
		if e.ID == nil || *e.ID == "" {
			return Session{}, errors.New("background session without an id")
		}
		// Daemon-hosted: attachable, log-readable, stoppable.
		s.ID, s.Kind, s.Attachable = *e.ID, KindBackground, true
		if e.PID != nil {
			s.PID = *e.PID
		}
	default:
		// Interactive: owned by another terminal window. Verified that
		// `claude attach` and `claude logs` both reject these with
		// "No job matching", so Attachable stays false.
		if e.PID == nil || *e.PID <= 0 {
			return Session{}, errors.New("interactive session without a pid")
		}
		s.ID = "pid:" + strconv.Itoa(*e.PID)
		s.Kind, s.PID, s.Attachable = KindInteractive, *e.PID, false
	}

	s.State, s.StateReason = e.state()
	if e.StartedAt > 0 {
		s.StartedAt = time.UnixMilli(e.StartedAt)
	}
	return s, nil
}

func (e claudeAgent) state() (State, string) {
	switch e.State {
	case "done":
		return StateDone, ClaudeReason
	}
	switch e.Status {
	case "busy":
		return StateWorking, ClaudeReason
	case "idle":
		return StateIdle, ClaudeReason
	case "waiting":
		// Not in the original contract, but the live listing does emit this,
		// with a waitingFor note. It is the one precise thing this source says.
		reason := claudeWaitingReason
		if e.WaitingFor != "" {
			reason += ": " + e.WaitingFor
		}
		return StateNeedsInput, reason
	}
	unknown := "the Claude Code daemon listing reported no state for this session"
	if e.Status != "" {
		unknown = fmt.Sprintf("the Claude Code daemon listing reported status %q, which hv does not recognise", e.Status)
	} else if e.State != "" {
		unknown = fmt.Sprintf("the Claude Code daemon listing reported state %q, which hv does not recognise", e.State)
	}
	return StateUnknown, unknown
}

// trimToJSONArray finds the outermost JSON array in command output, so one
// stray warning line on stdout does not cost us the whole fleet.
func trimToJSONArray(out []byte) ([]byte, bool) {
	start := bytes.IndexByte(out, '[')
	end := bytes.LastIndexByte(out, ']')
	if start < 0 || end < start {
		return nil, false
	}
	return out[start : end+1], true
}

var _ Source = (*ClaudeSource)(nil)
