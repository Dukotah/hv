// Package up is the file `hv up` reads: a checked-in description of the
// agents a project runs and how their panes are laid out, so a day of work
// starts with one command instead of the same ritual of opening, splitting
// and dragging dividers.
//
// # Format
//
// JSON, in a file called hv.json by default. JSON because hv reads it with
// the standard library alone (AGENTS.md: no new module dependency without an
// issue), because hv's own config file is JSON, and because a JSON Schema
// (docs/hv-up.schema.json) gives completion and checking in any editor that
// understands "$schema". TOML would read better by hand, but it would need a
// TOML library as a direct dependency; YAML would need a heavier one and
// brings its own surprises (the Norway problem, significant indentation).
//
// # What is checked, and when
//
// [Parse] checks the shape: every field known, every value the right type,
// names unique, at most one focused pane per session. [Check] checks the
// file against the machine: every folder exists, every agent is one hv
// knows, every worktree pane is in a git repository. Both run before
// anything starts, and every problem they find names the line and column
// of the field and its path in the document.
//
// # What belongs to a file
//
// A session `hv up` starts carries an origin label, "up:" and the file's
// absolute path ([Origin]), kept by the daemon with the session and in the
// roster, so it survives `hv restart`. `hv down` stops only sessions with
// that label: never one a person started, even under the same name. That
// is the only record of ownership; hv keeps no file of its own about it
// (docs/ROADMAP.md: no durable state beyond the roster).
package up

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/Dukotah/hv/internal/layout"
	"github.com/Dukotah/hv/internal/worktree"
)

// DefaultName is the file `hv up` looks for when none is given.
const DefaultName = "hv.json"

// SchemaURL is where the JSON Schema is published; `hv up -init` writes it
// into "$schema".
const SchemaURL = "https://raw.githubusercontent.com/Dukotah/hv/main/docs/hv-up.schema.json"

// Limits a real file never comes near.
const (
	maxSessions = 64
	maxPanes    = 32 // per session
	maxErrors   = 20
)

// Pos is a place in the file, both counted from 1. Col counts bytes.
type Pos struct {
	Line, Col int
}

// File is a parsed file.
type File struct {
	// Path is the file's absolute path; Dir is the folder it is in, which
	// every "dir" is relative to.
	Path, Dir string
	Sessions  []*Session
}

// Session is one session the file describes.
type Session struct {
	Name string
	// Prompt is typed into the session's agent, once, when it is ready.
	Prompt string
	Root   *Node
	Pos    Pos
	// Index is its place in the file, from 0.
	Index int
}

// Node is a split or a pane.
type Node struct {
	// Pane is set for a pane, and then nothing else is.
	Pane *Pane
	// Split is how the children are laid out: Columns side by side, Rows one
	// above the other.
	Split layout.Orient
	// Ratio is the first child's share of a two-way split, 0 meaning even.
	Ratio    float64
	Children []*Node
	Pos      Pos
}

// Pane is one pane.
type Pane struct {
	// Name labels the pane in hv up's output; optional.
	Name string
	// Agent is an agent's name from hv's registry or the config file;
	// Command is a command line to run instead. Neither: the configured
	// default agent.
	Agent   string
	Command []string
	// Dir is the folder as written; Abs is it made absolute against the
	// file's folder.
	Dir, Abs string
	// Worktree, when set, starts the pane in the hv worktree of that name of
	// the repository Abs is in, making it the first time.
	Worktree string
	Focus    bool
	Pos      Pos

	// Argv is the command resolved by [Check].
	Argv []string

	path              string // where it is in the document, for errors
	dirPos, agentPos  Pos
	worktreePos       Pos
	agentOrCommandPos Pos
}

// Label names the pane to a person: its name, or the agent or program and
// the folder.
func (p *Pane) Label() string {
	what := p.Agent
	if what == "" && len(p.Command) > 0 {
		what = filepath.Base(p.Command[0])
	}
	if what == "" {
		what = "default agent"
	}
	where := p.Dir
	if p.Worktree != "" {
		where += " (worktree " + p.Worktree + ")"
	}
	label := what + " in " + where
	if p.Name != "" {
		label = p.Name + ": " + label
	}
	return label
}

// Panes is the session's panes in layout order.
func (s *Session) Panes() []*Pane {
	var out []*Pane
	var walk func(n *Node)
	walk = func(n *Node) {
		if n == nil {
			return
		}
		if n.Pane != nil {
			out = append(out, n.Pane)
			return
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(s.Root)
	return out
}

// Origin is the label a session started from the file at path carries.
func Origin(path string) string { return "up:" + filepath.Clean(path) }

// Error is one problem in a file, at a place in it.
type Error struct {
	File string
	Pos  Pos
	// Field is the path to the value in the document: sessions[0].layout.dir.
	Field string
	Msg   string
}

func (e *Error) Error() string {
	at := e.File
	if e.Pos.Line > 0 {
		at = fmt.Sprintf("%s:%d:%d", e.File, e.Pos.Line, e.Pos.Col)
	}
	if e.Field != "" {
		return fmt.Sprintf("%s: %s: %s", at, e.Field, e.Msg)
	}
	return fmt.Sprintf("%s: %s", at, e.Msg)
}

// errs collects problems, up to maxErrors.
type errs struct {
	file string
	list []error
}

func (e *errs) add(pos Pos, field, format string, a ...any) {
	if len(e.list) < maxErrors {
		e.list = append(e.list, &Error{File: e.file, Pos: pos, Field: field, Msg: fmt.Sprintf(format, a...)})
	}
}

func (e *errs) err() error { return errors.Join(e.list...) }

// Parse reads a file's bytes. display is the name errors use; path is its
// absolute path. It checks the shape only: see [Check] for the rest. The
// error, when there is one, is every problem found (errors.Join of
// [*Error]), each naming a line.
func Parse(display, path string, data []byte) (*File, error) {
	e := &errs{file: display}
	if len(data) > MaxSize {
		e.add(Pos{}, "", "the file is %d bytes; hv up reads at most %d", len(data), MaxSize)
		return nil, e.err()
	}
	root, err := parseJSON(data)
	if err != nil {
		var at *errAt
		if errors.As(err, &at) {
			e.add(at.pos, "", "%s", at.msg)
		} else {
			e.add(Pos{}, "", "%v", err)
		}
		return nil, e.err()
	}
	f := &File{Path: filepath.Clean(path), Dir: filepath.Dir(filepath.Clean(path))}
	p := &parser{e: e, f: f}
	p.file(root)
	if err := e.err(); err != nil {
		return nil, err
	}
	return f, nil
}

type parser struct {
	e *errs
	f *File
}

// object checks v is an object holding only the given fields.
func (p *parser) object(v *value, path string, known ...string) bool {
	if v.kind != kObject {
		p.e.add(v.pos, path, "must be an object, not %s", v.kind)
		return false
	}
	for i, k := range v.keys {
		ok := false
		for _, want := range known {
			if k == want {
				ok = true
			}
		}
		if !ok {
			p.e.add(v.keyPos[i], join(path, k), "is not a field hv up knows here (known: %s)", strings.Join(known, ", "))
		}
	}
	return true
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func (p *parser) str(v *value, path string) (string, bool) {
	if v.kind != kString {
		p.e.add(v.pos, path, "must be a string, not %s", v.kind)
		return "", false
	}
	return v.str, true
}

func (p *parser) file(v *value) {
	if !p.object(v, "", "$schema", "sessions") {
		return
	}
	if s, ok := v.fields["$schema"]; ok {
		p.str(s, "$schema")
	}
	list, ok := v.fields["sessions"]
	if !ok {
		p.e.add(v.pos, "", "there is no \"sessions\" list, so there is nothing to start")
		return
	}
	if list.kind != kArray {
		p.e.add(list.pos, "sessions", "must be a list, not %s", list.kind)
		return
	}
	if len(list.items) == 0 {
		p.e.add(list.pos, "sessions", "is empty, so there is nothing to start")
	}
	if len(list.items) > maxSessions {
		p.e.add(list.pos, "sessions", "has %d sessions; hv up takes at most %d", len(list.items), maxSessions)
		return
	}
	names := map[string]Pos{}
	for i, sv := range list.items {
		path := fmt.Sprintf("sessions[%d]", i)
		s := p.session(sv, path)
		if s == nil {
			continue
		}
		s.Index = i
		if prev, dup := names[s.Name]; dup && s.Name != "" {
			p.e.add(sv.fields["name"].pos, path+".name", "%q is already the name of the session on line %d; names must be unique", s.Name, prev.Line)
		}
		names[s.Name] = s.Pos
		p.f.Sessions = append(p.f.Sessions, s)
	}
}

func (p *parser) session(v *value, path string) *Session {
	if !p.object(v, path, "name", "prompt", "layout") {
		return nil
	}
	s := &Session{Pos: v.pos}
	if nv, ok := v.fields["name"]; !ok {
		p.e.add(v.pos, path, "has no \"name\": every session needs one, which is how hv up knows it is already running")
	} else if name, ok := p.str(nv, path+".name"); ok {
		if msg := badName(name); msg != "" {
			p.e.add(nv.pos, path+".name", "%s", msg)
		}
		s.Name = name
	}
	if pv, ok := v.fields["prompt"]; ok {
		if prompt, ok := p.str(pv, path+".prompt"); ok {
			if strings.TrimSpace(prompt) == "" {
				p.e.add(pv.pos, path+".prompt", "is empty; leave it out to start the agent without one")
			}
			s.Prompt = prompt
		}
	}
	lv, ok := v.fields["layout"]
	if !ok {
		p.e.add(v.pos, path, "has no \"layout\": give at least one pane, like {\"agent\": \"claude\", \"dir\": \".\"}")
		return s
	}
	s.Root = p.node(lv, path+".layout", 0)
	panes := s.Panes()
	if len(panes) > maxPanes {
		p.e.add(lv.pos, path+".layout", "has %d panes; a session takes at most %d", len(panes), maxPanes)
	}
	var focused *Pane
	paneNames := map[string]bool{}
	for _, pn := range panes {
		if pn.Focus {
			if focused != nil {
				p.e.add(pn.Pos, pn.path+".focus", "a second focused pane (the first is on line %d); only one pane can have the focus", focused.Pos.Line)
			}
			focused = pn
		}
		if pn.Name != "" {
			if paneNames[pn.Name] {
				p.e.add(pn.Pos, pn.path+".name", "%q names another pane in this session too", pn.Name)
			}
			paneNames[pn.Name] = true
		}
	}
	if s.Prompt != "" && len(panes) > 0 && panes[0].Agent == "" && len(panes[0].Command) > 0 {
		p.e.add(v.fields["prompt"].pos, path+".prompt", "goes to the session's first pane, which runs a command, not an agent")
	}
	return s
}

// badName says what is wrong with a session name, or "".
func badName(name string) string {
	switch {
	case strings.TrimSpace(name) == "":
		return "is empty"
	case name != strings.TrimSpace(name):
		return "starts or ends with a space"
	case len(name) > 64:
		return "is longer than 64 bytes"
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "holds a control character"
		}
	}
	return ""
}

func (p *parser) node(v *value, path string, depth int) *Node {
	if v.kind != kObject {
		p.e.add(v.pos, path, "must be an object (a pane, or a split with \"panes\"), not %s", v.kind)
		return nil
	}
	if _, split := v.fields["split"]; split {
		return p.split(v, path, depth)
	}
	if _, panes := v.fields["panes"]; panes {
		p.e.add(v.pos, path, "has \"panes\" but no \"split\": say \"columns\" (side by side) or \"rows\" (one above the other)")
		return nil
	}
	pn := p.pane(v, path)
	if pn == nil {
		return nil
	}
	return &Node{Pane: pn, Pos: v.pos}
}

func (p *parser) split(v *value, path string, depth int) *Node {
	if !p.object(v, path, "split", "ratio", "panes") {
		return nil
	}
	n := &Node{Pos: v.pos}
	sv := v.fields["split"]
	if s, ok := p.str(sv, path+".split"); ok {
		switch s {
		case "columns":
			n.Split = layout.Columns
		case "rows":
			n.Split = layout.Rows
		default:
			p.e.add(sv.pos, path+".split", "is %q; it must be \"columns\" (side by side) or \"rows\" (one above the other)", s)
		}
	}
	pv, ok := v.fields["panes"]
	if !ok {
		p.e.add(v.pos, path, "is a split with no \"panes\" list")
		return nil
	}
	if pv.kind != kArray {
		p.e.add(pv.pos, path+".panes", "must be a list, not %s", pv.kind)
		return nil
	}
	if len(pv.items) < 2 {
		p.e.add(pv.pos, path+".panes", "has %d; a split needs at least 2 (a single pane needs no split)", len(pv.items))
	}
	if len(pv.items) > maxPanes {
		p.e.add(pv.pos, path+".panes", "has %d; a session takes at most %d panes", len(pv.items), maxPanes)
		return nil
	}
	if rv, ok := v.fields["ratio"]; ok {
		switch {
		case rv.kind != kNumber:
			p.e.add(rv.pos, path+".ratio", "must be a number, not %s", rv.kind)
		case len(pv.items) != 2:
			p.e.add(rv.pos, path+".ratio", "only means something for a split of exactly 2 panes (%d share the space evenly)", len(pv.items))
		case !(rv.num >= 0.1 && rv.num <= 0.9) || math.IsNaN(rv.num):
			p.e.add(rv.pos, path+".ratio", "is %v; it is the first pane's share, from 0.1 to 0.9", rv.num)
		default:
			n.Ratio = rv.num
		}
	}
	for i, cv := range pv.items {
		if c := p.node(cv, fmt.Sprintf("%s.panes[%d]", path, i), depth+1); c != nil {
			n.Children = append(n.Children, c)
		}
	}
	if len(n.Children) < 2 {
		return nil
	}
	return n
}

func (p *parser) pane(v *value, path string) *Pane {
	if !p.object(v, path, "name", "agent", "command", "dir", "worktree", "focus") {
		return nil
	}
	pn := &Pane{Pos: v.pos, path: path, Dir: ".", dirPos: v.pos}
	if nv, ok := v.fields["name"]; ok {
		if name, ok := p.str(nv, path+".name"); ok {
			if msg := badName(name); msg != "" {
				p.e.add(nv.pos, path+".name", "%s", msg)
			}
			pn.Name = name
		}
	}
	av, hasAgent := v.fields["agent"]
	cv, hasCommand := v.fields["command"]
	if hasAgent && hasCommand {
		p.e.add(cv.pos, path+".command", "give \"agent\" or \"command\", not both")
	}
	if hasAgent {
		pn.agentPos = av.pos
		if a, ok := p.str(av, path+".agent"); ok {
			if strings.TrimSpace(a) == "" {
				p.e.add(av.pos, path+".agent", "is empty; leave it out for the configured default agent")
			}
			pn.Agent = strings.TrimSpace(a)
		}
	}
	if hasCommand {
		pn.agentOrCommandPos = cv.pos
		if cv.kind != kArray {
			p.e.add(cv.pos, path+".command", "must be a list of strings, like [\"go\", \"test\", \"./...\"], not %s", cv.kind)
		} else {
			if len(cv.items) == 0 {
				p.e.add(cv.pos, path+".command", "is empty")
			}
			for i, it := range cv.items {
				if s, ok := p.str(it, fmt.Sprintf("%s.command[%d]", path, i)); ok {
					pn.Command = append(pn.Command, s)
				}
			}
			if len(pn.Command) > 0 && strings.TrimSpace(pn.Command[0]) == "" {
				p.e.add(cv.pos, path+".command", "starts with an empty program name")
			}
		}
	}
	if dv, ok := v.fields["dir"]; ok {
		pn.dirPos = dv.pos
		if d, ok := p.str(dv, path+".dir"); ok {
			if strings.TrimSpace(d) == "" {
				p.e.add(dv.pos, path+".dir", "is empty; leave it out, or write \".\", for the file's own folder")
			} else {
				pn.Dir = d
			}
		}
	}
	pn.Abs = pn.Dir
	if !filepath.IsAbs(pn.Abs) {
		pn.Abs = filepath.Join(p.f.Dir, pn.Dir)
	}
	pn.Abs = filepath.Clean(pn.Abs)
	if wv, ok := v.fields["worktree"]; ok {
		pn.worktreePos = wv.pos
		if w, ok := p.str(wv, path+".worktree"); ok {
			if err := worktree.ValidName(w); err != nil {
				p.e.add(wv.pos, path+".worktree", "%v", err)
			}
			pn.Worktree = w
		}
	}
	if fv, ok := v.fields["focus"]; ok {
		if fv.kind != kBool {
			p.e.add(fv.pos, path+".focus", "must be true or false, not %s", fv.kind)
		} else {
			pn.Focus = fv.bool
		}
	}
	return pn
}
