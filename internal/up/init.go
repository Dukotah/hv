package up

import (
	"bytes"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"

	"github.com/Dukotah/hv/internal/agents"
	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/roster"
	"github.com/Dukotah/hv/internal/worktree"
)

// The on-disk shape, for writing a starter file. Field order here is the
// order -init writes them in.
type fileOut struct {
	Schema   string       `json:"$schema"`
	Sessions []sessionOut `json:"sessions"`
}

type sessionOut struct {
	Name   string   `json:"name"`
	Layout *nodeOut `json:"layout"`
}

type nodeOut struct {
	Split    string     `json:"split,omitempty"`
	Ratio    float64    `json:"ratio,omitempty"`
	Panes    []*nodeOut `json:"panes,omitempty"`
	Agent    string     `json:"agent,omitempty"`
	Command  []string   `json:"command,omitempty"`
	Dir      string     `json:"dir,omitempty"`
	Worktree string     `json:"worktree,omitempty"`
	Focus    bool       `json:"focus,omitempty"`
}

// Starter writes a file that brings back what is running now: one session
// per entry, with its panes, splits, ratios and focus, the way the roster
// records them for `hv restore`. Folders are written relative to dir, where
// the file will be. An agent is written by name, not by the command line
// it runs now: a restored agent runs a resume command, which a checked-in
// file should not repeat. A pane in an hv worktree is written as the
// repository's folder and the worktree's name.
func Starter(dir string, list []roster.Entry) ([]byte, error) {
	out := fileOut{Schema: SchemaURL, Sessions: []sessionOut{}}
	for _, e := range list {
		panes := map[layout.ID]roster.Pane{}
		for _, p := range e.PaneList() {
			panes[p.ID] = p
		}
		tree := e.Tree()
		if tree.Root == nil {
			continue
		}
		var conv func(n *layout.NodeDoc) *nodeOut
		conv = func(n *layout.NodeDoc) *nodeOut {
			if n.A == nil || n.B == nil {
				return paneOut(dir, panes[n.ID], n.ID == tree.Focus && len(panes) > 1)
			}
			o := &nodeOut{Split: "columns", Panes: []*nodeOut{conv(n.A), conv(n.B)}}
			if n.Orient == layout.Rows {
				o.Split = "rows"
			}
			r := math.Round(n.Ratio*100) / 100
			if r != 0.5 && r >= 0.1 && r <= 0.9 {
				o.Ratio = r
			}
			return o
		}
		out.Sessions = append(out.Sessions, sessionOut{Name: e.Name, Layout: conv(tree.Root)})
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func paneOut(dir string, p roster.Pane, focus bool) *nodeOut {
	o := &nodeOut{Focus: focus}
	if a, ok := agents.ForCommand(p.Command); ok {
		o.Agent = a.Name
	} else {
		o.Command = p.Command
	}
	where := p.Dir
	if w, ok := worktree.Of(p.Dir); ok && w.Repo != "" {
		where, o.Worktree = w.Repo, w.Name
	}
	o.Dir = relDir(dir, where)
	return o
}

// relDir is where, relative to dir when that is shorter to read, with
// forward slashes so the file reads the same on every OS.
func relDir(dir, where string) string {
	if where == "" {
		return "."
	}
	if rel, err := filepath.Rel(dir, where); err == nil && !strings.HasPrefix(rel, ".."+string(filepath.Separator)+"..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(where)
}
