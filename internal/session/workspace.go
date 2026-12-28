package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Dukotah/hv/internal/layout"
)

// ActivePanes returns the part of Panes that goes with the active layout.
// Older managers omit the workspace on each pane and return just one layout.
func (in Info) ActivePanes() []PaneInfo {
	if len(in.Workspaces) <= 1 || len(in.Panes) == 0 || in.Panes[0].Workspace == "" {
		return in.Panes
	}
	for i, p := range in.Panes {
		if p.Workspace == in.Workspace {
			end := i + 1
			for end < len(in.Panes) && in.Panes[end].Workspace == in.Workspace {
				end++
			}
			return in.Panes[i:end:end]
		}
	}
	return nil
}

// Workspace errors reported by [Mux] and remote managers.
var (
	// ErrNoWorkspace means the session has no workspace with that name.
	ErrNoWorkspace = errors.New("session: no such workspace")
	// ErrWorkspaceExists means a workspace with that name already exists.
	ErrWorkspaceExists = errors.New("session: workspace already exists")
	// ErrWorkspaceNotEmpty means closing a workspace was refused because it
	// still holds panes. Move or close its panes first so nothing is lost.
	ErrWorkspaceNotEmpty = errors.New("session: workspace is not empty")
	// ErrLastWorkspace means the session's only remaining workspace cannot be closed.
	ErrLastWorkspace = errors.New("session: cannot close the only workspace")
	// ErrWorkspaceName means a workspace name is empty, too long, or contains
	// control characters.
	ErrWorkspaceName = errors.New("session: invalid workspace name")
)

// maxWorkspaceNameRunes bounds workspace names so status rows and protocol
// frames stay bounded.
const maxWorkspaceNameRunes = 64

// workspaceError pairs a sentinel (for errors.Is) with a clean, actionable
// message suitable for the UI status row without internal package prefixes.
type workspaceError struct {
	sentinel error
	msg      string
}

func (e *workspaceError) Error() string { return e.msg }
func (e *workspaceError) Unwrap() error { return e.sentinel }

// Workspacer is the optional ability to manage named workspaces within a
// session. It is not on [Manager], whose method set is frozen, so callers
// type-assert it as they do [RatioSetter]. Both [*Mux] and the daemon client
// implement it.
type Workspacer interface {
	CreateWorkspace(ctx context.Context, id ID, name string) (Info, error)
	RenameWorkspace(ctx context.Context, id ID, oldName, newName string) (Info, error)
	SwitchWorkspace(ctx context.Context, id ID, name string) (Info, error)
	CloseWorkspace(ctx context.Context, id ID, name string) (Info, error)
	MovePaneToWorkspace(ctx context.Context, id ID, pane PaneID, workspace string) (Info, error)
}

var _ Workspacer = (*Mux)(nil)

// cleanWorkspaceName trims and validates a workspace name.
func cleanWorkspaceName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", &workspaceError{sentinel: ErrWorkspaceName, msg: "workspace name cannot be empty"}
	}
	if utf8.RuneCountInString(name) > maxWorkspaceNameRunes {
		return "", &workspaceError{
			sentinel: ErrWorkspaceName,
			msg:      fmt.Sprintf("workspace name is too long (max %d characters)", maxWorkspaceNameRunes),
		}
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", &workspaceError{sentinel: ErrWorkspaceName, msg: "workspace name cannot contain control characters"}
		}
	}
	return name, nil
}

func (s *sess) nextWorkspaceNameLocked() string {
	for n := s.set.Len() + 1; ; n++ {
		name := fmt.Sprintf("ws%d", n)
		if _, err := s.set.Workspace(name); err != nil {
			return name
		}
	}
}

func (s *sess) workspacesLocked() []WorkspaceInfo {
	names := s.set.Names()
	out := make([]WorkspaceInfo, 0, len(names))
	for _, name := range names {
		ws, err := s.set.Workspace(name)
		if err != nil {
			continue
		}
		count := 0
		for _, pid := range ws.Panes() {
			if _, ok := s.panes[pid]; ok {
				count++
			}
		}
		out = append(out, WorkspaceInfo{Name: ws.Name, Panes: count})
	}
	return out
}

// CreateWorkspace adds a named empty workspace to the session and makes it
// active. An empty name auto-generates the next unused "wsN" name. Panes in
// previously active workspaces keep running and keep their size.
func (m *Mux) CreateWorkspace(ctx context.Context, id ID, name string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	s, err := m.session(id)
	if err != nil {
		return Info{}, err
	}
	var cleaned string
	if strings.TrimSpace(name) != "" {
		cleaned, err = cleanWorkspaceName(name)
		if err != nil {
			return Info{}, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killed {
		return Info{}, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	if cleaned == "" {
		cleaned = s.nextWorkspaceNameLocked()
	}
	if _, err := s.set.Add(cleaned); err != nil {
		if errors.Is(err, layout.ErrExists) {
			return Info{}, &workspaceError{
				sentinel: ErrWorkspaceExists,
				msg:      fmt.Sprintf("workspace %q already exists", cleaned),
			}
		}
		return Info{}, fmt.Errorf("session: create workspace: %w", err)
	}
	if err := s.set.Activate(cleaned); err != nil {
		return Info{}, fmt.Errorf("session: create workspace: %w", err)
	}
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id})
	return s.infoLocked(), nil
}

// RenameWorkspace renames oldName (or the active workspace when oldName is
// empty) to newName.
func (m *Mux) RenameWorkspace(ctx context.Context, id ID, oldName, newName string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	cleaned, err := cleanWorkspaceName(newName)
	if err != nil {
		return Info{}, err
	}
	s, err := m.session(id)
	if err != nil {
		return Info{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killed {
		return Info{}, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	target := strings.TrimSpace(oldName)
	if target == "" {
		target = s.set.Active().Name
	}
	if err := s.set.RenameWorkspace(target, cleaned); err != nil {
		switch {
		case errors.Is(err, layout.ErrNotFound):
			return Info{}, &workspaceError{
				sentinel: ErrNoWorkspace,
				msg:      fmt.Sprintf("no workspace named %q", target),
			}
		case errors.Is(err, layout.ErrExists):
			return Info{}, &workspaceError{
				sentinel: ErrWorkspaceExists,
				msg:      fmt.Sprintf("workspace %q already exists", cleaned),
			}
		default:
			return Info{}, fmt.Errorf("session: rename workspace: %w", err)
		}
	}
	s.publishLocked(Event{Kind: EventLayout, Session: s.id})
	return s.infoLocked(), nil
}

// SwitchWorkspace activates the named workspace. Panes in inactive workspaces
// keep running and keep their existing size; panes in the newly active
// workspace are laid out to the current viewport and keep their per-workspace
// focus.
func (m *Mux) SwitchWorkspace(ctx context.Context, id ID, name string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	s, err := m.session(id)
	if err != nil {
		return Info{}, err
	}
	target := strings.TrimSpace(name)
	if target == "" {
		return Info{}, &workspaceError{sentinel: ErrNoWorkspace, msg: "workspace name cannot be empty"}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killed {
		return Info{}, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	if s.set.Active().Name == target {
		return s.infoLocked(), nil
	}
	if err := s.set.Activate(target); err != nil {
		if errors.Is(err, layout.ErrNotFound) {
			return Info{}, &workspaceError{
				sentinel: ErrNoWorkspace,
				msg:      fmt.Sprintf("no workspace named %q", target),
			}
		}
		return Info{}, fmt.Errorf("session: switch workspace: %w", err)
	}
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id})
	return s.infoLocked(), nil
}

// CloseWorkspace removes an empty workspace (or the active workspace when name
// is empty). Closing the only remaining workspace or a workspace that still
// holds panes is refused with an actionable explanation so running panes are
// never hidden or lost.
func (m *Mux) CloseWorkspace(ctx context.Context, id ID, name string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	s, err := m.session(id)
	if err != nil {
		return Info{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killed {
		return Info{}, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	target := strings.TrimSpace(name)
	if target == "" {
		target = s.set.Active().Name
	}
	ws, err := s.set.Workspace(target)
	if err != nil {
		return Info{}, &workspaceError{
			sentinel: ErrNoWorkspace,
			msg:      fmt.Sprintf("no workspace named %q", target),
		}
	}
	if s.set.Len() <= 1 {
		return Info{}, &workspaceError{
			sentinel: ErrLastWorkspace,
			msg:      "cannot close the only workspace",
		}
	}
	live := 0
	for _, pid := range ws.Panes() {
		if _, ok := s.panes[pid]; ok {
			live++
		}
	}
	if live > 0 {
		what := fmt.Sprintf("%d panes; move or close them first", live)
		if live == 1 {
			what = "1 pane; move or close it first"
		}
		return Info{}, &workspaceError{
			sentinel: ErrWorkspaceNotEmpty,
			msg:      fmt.Sprintf("workspace %q still has %s", ws.Name, what),
		}
	}
	if err := s.set.RemoveWorkspace(ws.Name); err != nil {
		return Info{}, fmt.Errorf("session: close workspace: %w", err)
	}
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id})
	return s.infoLocked(), nil
}

// MovePaneToWorkspace moves a pane (or the active workspace's focused pane when
// pane is empty) into workspace. The pane keeps running; the source workspace
// reclaims its space immediately, and the destination workspace focuses the
// moved pane.
func (m *Mux) MovePaneToWorkspace(ctx context.Context, id ID, pane PaneID, workspace string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	s, err := m.session(id)
	if err != nil {
		return Info{}, err
	}
	dstName := strings.TrimSpace(workspace)
	if dstName == "" {
		return Info{}, &workspaceError{sentinel: ErrNoWorkspace, msg: "destination workspace name cannot be empty"}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killed {
		return Info{}, fmt.Errorf("%w: %s", ErrNoSession, id)
	}
	if pane == "" {
		pane = s.set.Active().Focus()
	}
	if pane == "" {
		return Info{}, fmt.Errorf("%w: no focused pane", ErrNoPane)
	}
	if _, ok := s.panes[pane]; !ok {
		return Info{}, fmt.Errorf("%w: %s", ErrNoPane, pane)
	}
	dst, err := s.set.Workspace(dstName)
	if err != nil {
		return Info{}, &workspaceError{
			sentinel: ErrNoWorkspace,
			msg:      fmt.Sprintf("no workspace named %q", dstName),
		}
	}
	src, ok := s.set.Find(pane)
	if !ok {
		return Info{}, fmt.Errorf("%w: %s", ErrNoPane, pane)
	}
	if src == dst {
		return s.infoLocked(), nil
	}
	if err := s.set.MoveLeaf(pane, dst.Name, layout.Columns); err != nil {
		return Info{}, fmt.Errorf("session: move pane: %w", err)
	}
	_ = dst.SetFocus(pane)
	s.applyGeometryLocked()
	s.publishLocked(Event{Kind: EventLayout, Session: s.id, Pane: pane})
	return s.infoLocked(), nil
}
