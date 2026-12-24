package agentapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
	"github.com/Dukotah/hv/internal/worktree"
)

// StartOptions shapes [API.Start].
type StartOptions struct {
	// Dir is the project directory the agent starts in. Required.
	Dir string
	// Name is the session name; "" means the directory's base name.
	Name string
	// Command overrides [API.DefaultCommand].
	Command []string
	// Prompt, when set, is sent once the agent is ready (at rest), the way
	// [API.Send] sends: one paste, then submit.
	Prompt string
	// ReadyTimeout bounds how long to wait for the agent to be ready for
	// Prompt; 0 means 90s.
	ReadyTimeout time.Duration
	// Cols and Rows size the pane; 0 means 120x40. There is no terminal to
	// take a size from, and agent TUIs are cramped at 80x24.
	Cols, Rows int
	// Worktree, when set, starts the agent in a new git worktree of the
	// repository Dir is in, rather than in Dir. An empty Name is derived from
	// the session name (or the command) and made unique; a name given is
	// never reused unless Reuse says so. Dir is [API.WorktreeDir] when empty.
	Worktree *worktree.CreateOptions
}

// StartResult is what [API.Start] did.
type StartResult struct {
	Schema int   `json:"schema"`
	Agent  Agent `json:"agent"`
	// PromptSent is true when Prompt was typed and submitted. When a prompt was
	// asked for and not sent, PromptError says why: most often the agent
	// stopped on a question first (a folder-trust dialog, a login), which
	// [API.Peek] will show.
	PromptSent  bool   `json:"promptSent"`
	PromptError string `json:"promptError,omitempty"`
}

// Start creates a session running an agent in a directory and, optionally,
// hands it a first prompt.
func (a *API) Start(ctx context.Context, o StartOptions) (StartResult, error) {
	out := StartResult{Schema: Schema}
	if o.Dir == "" {
		return out, fmt.Errorf("%w: a project directory is required", ErrBadInput)
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return out, fmt.Errorf("%w: %v", ErrBadInput, err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return out, fmt.Errorf("%w: %s is not a directory", ErrBadInput, dir)
	}
	cmd := o.Command
	if len(cmd) == 0 {
		cmd = a.DefaultCommand
	}
	if len(cmd) == 0 {
		return out, fmt.Errorf("%w: no command to run", ErrBadInput)
	}
	name := o.Name
	if o.Worktree != nil {
		w, err := a.makeWorktree(ctx, dir, name, cmd, *o.Worktree)
		if err != nil {
			return out, err
		}
		dir = w.Path
		if name == "" {
			name = w.Name
		}
	}
	if name == "" {
		name = filepath.Base(dir)
	}
	cols, rows := o.Cols, o.Rows
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 40
	}
	info, err := a.Conn.CreateSession(ctx, daemon.SessionCreateRequest{
		Name: name, CWD: dir, Command: cmd, Cols: cols, Rows: rows,
	})
	if err != nil {
		return out, fmt.Errorf("create session: %w", err)
	}
	out.Agent = a.read(ctx, info, a.hooks(ctx), 0).agent
	if o.Prompt == "" {
		return out, nil
	}

	ready := o.ReadyTimeout
	if ready <= 0 {
		ready = 90 * time.Second
	}
	// Ready means at rest: the same test Send applies, so the prompt is sent
	// the moment Send would accept it and never into a dialog.
	end := a.now().Add(ready)
	for {
		res, err := a.Send(ctx, info.ID, o.Prompt, SendOptions{Confirm: 3 * time.Second})
		if err == nil {
			out.PromptSent = true
			out.Agent, _ = a.Status(ctx, info.ID)
			return out, nil
		}
		// An agent no manifest identifies will never read as ready, so there
		// is nothing to wait for; neither is there for one that has exited.
		hopeless := res.Agent.ID != "" && (res.Agent.Harness == "" || res.Agent.Exited)
		if !errors.Is(err, ErrRefused) || hopeless || !a.now().Before(end) {
			out.PromptError = err.Error()
			if ag, serr := a.Status(ctx, info.ID); serr == nil {
				out.Agent = ag
			} else if res.Agent.ID != "" {
				out.Agent = res.Agent
			}
			return out, nil
		}
		select {
		case <-ctx.Done():
			out.PromptError = ctx.Err().Error()
			return out, nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// makeWorktree makes (or with Reuse finds) the worktree for [API.Start].
func (a *API) makeWorktree(ctx context.Context, dir, name string, cmd []string, o worktree.CreateOptions) (worktree.Worktree, error) {
	if o.Dir == "" {
		o.Dir = a.WorktreeDir
	}
	if o.Name == "" {
		o.Name, o.Unique = WorktreeName(name, cmd), true
	}
	if err := worktree.ValidName(o.Name); err != nil {
		return worktree.Worktree{}, fmt.Errorf("%w: %v", ErrBadInput, err)
	}
	w, _, err := worktree.Create(ctx, dir, o)
	if err != nil {
		if errors.Is(err, worktree.ErrExists) || errors.Is(err, worktree.ErrRefused) {
			return w, fmt.Errorf("%w: worktree: %v", ErrBadInput, err)
		}
		return w, fmt.Errorf("worktree: %w", err)
	}
	return w, nil
}

// WorktreeName is the worktree name hv picks when none is given: the agent's
// session name if it has one, else the program it runs ("claude"), cut down
// to the characters a worktree name may hold.
func WorktreeName(session string, cmd []string) string {
	src := session
	if src == "" && len(cmd) > 0 {
		src = cmd[0]
		if i := strings.LastIndexAny(src, `/\`); i >= 0 {
			src = src[i+1:]
		}
		src = strings.TrimSuffix(src, ".exe")
	}
	var b strings.Builder
	for _, r := range src {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	n := strings.Trim(b.String(), ".-_")
	for strings.Contains(n, "..") {
		n = strings.ReplaceAll(n, "..", ".")
	}
	if len(n) > 48 {
		n = strings.TrimRight(n[:48], ".-_")
	}
	if worktree.ValidName(n) != nil {
		return "agent"
	}
	return n
}

// Stop ends an agent's session, killing its process tree. Force skips the
// polite signal.
func (a *API) Stop(ctx context.Context, ref string, force bool) (Agent, error) {
	list, err := a.Conn.ListSessions(ctx)
	if err != nil {
		return Agent{}, err
	}
	s, err := Resolve(list, ref)
	if err != nil {
		return Agent{}, err
	}
	ag := a.read(ctx, s, nil, 0).agent
	if err := a.Conn.KillSession(ctx, s.ID, force); err != nil {
		return ag, err
	}
	ag.State, ag.Bucket, ag.Source, ag.Why = StateGone, BucketExited, SourceNone, "stopped by request"
	return ag, nil
}
