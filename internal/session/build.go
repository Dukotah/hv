package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Dukotah/hv/internal/layout"
)

// Building a whole session from a description of it: every pane, and the
// tree they sit in, splits, ratios, focus and zoom. `hv restore` uses it to
// bring back a session the roster recorded.
//
// A Manager has no verb that takes a tree. Build makes one the way a person
// would: it creates the session with the tree's first pane, then splits a
// pane for each split in the tree, and last moves each divider to its ratio.
// Splitting the pane that stands for a node's whole space, with the node's
// orientation, puts the old pane first and the new one second, exactly the
// node's two children; so the tree that comes out has the same shape as the
// one that went in.
//
// A pane that will not start costs only itself. Its sibling takes its space,
// as closing it would have, and the rest of the tree is built around it. The
// caller is told, leaf by leaf, what started, what did not and why.

// LeafStart is how to start one leaf's pane.
type LeafStart struct {
	// Pane is what to run. Build sets Target and Split.
	Pane PaneSpec
	// Fallback, when set, is the command to use instead if Pane's has already
	// exited within Build's grace period: an agent asked to continue a
	// conversation that is not there exits at once.
	Fallback []string
}

// LeafResult is what happened to one leaf.
type LeafResult struct {
	// Leaf is the leaf's id in the description.
	Leaf layout.ID
	// Pane is the pane it became; empty when it was not started.
	Pane PaneID
	// Command is what the pane ended up running.
	Command []string
	// Err is why a leaf was not started.
	Err error
	// Notice is set instead of Err for a leaf the caller chose not to start
	// (see [Build]'s plan).
	Notice string
}

// Started reports whether the leaf has a pane now.
func (r LeafResult) Started() bool { return r.Pane != "" }

// BuildSpec describes a session to build.
type BuildSpec struct {
	Name string
	// Origin is passed to [CreateSpec].Origin.
	Origin string
	// Cols and Rows are the session's size. Zero means the Manager's default.
	Cols, Rows int
	// Tree is the layout: its root, focus and zoom. Leaf ids name panes in
	// the caller's description, not in any Manager.
	Tree layout.WorkspaceDoc
}

// Built is what [Build] did.
type Built struct {
	// ID is the new session, or empty when no pane could be started.
	ID ID
	// Leaves has one result per leaf of the tree, in tree order.
	Leaves []LeafResult
	// Layout is set when the panes are up but the tree could not be made
	// exactly as described: a ratio, the focus or the zoom. The session is
	// usable either way.
	Layout error
}

// ErrSkipped is the error a [Plan] returns, wrapped with a notice, for a leaf
// that is deliberately not started. Build records the notice instead of a
// failure.
var ErrSkipped = errors.New("not started")

// Plan says how to start one leaf. An error means the leaf is not started; an
// error that wraps [ErrSkipped] is a choice, not a failure, and its text is
// the notice.
type Plan func(ctx context.Context, leaf layout.ID) (LeafStart, error)

// Build creates the session spec describes, starting each leaf as plan says.
// grace is how long a pane started with a Fallback is watched before it is
// trusted.
//
// The returned error is set only when the session could not be made at all:
// no leaf started. Built says which leaves failed in every case.
func Build(ctx context.Context, m Manager, spec BuildSpec, plan Plan, grace time.Duration) (Built, error) {
	b := &builder{m: m, spec: spec, plan: plan, grace: grace, results: map[layout.ID]*LeafResult{}, pane: map[layout.ID]PaneID{}}
	root := spec.Tree.Root
	order := root.Leaves()
	for _, l := range order {
		b.results[l] = &LeafResult{Leaf: l}
	}
	built, err := b.build(ctx, root)
	out := Built{ID: b.id}
	for _, l := range order {
		out.Leaves = append(out.Leaves, *b.results[l])
	}
	if err != nil {
		return out, err
	}
	out.Layout = b.arrange(ctx, built)
	return out, nil
}

type builder struct {
	m       Manager
	spec    BuildSpec
	plan    Plan
	grace   time.Duration
	id      ID
	results map[layout.ID]*LeafResult
	pane    map[layout.ID]PaneID // leaf in the description -> pane it became
}

// tried reports whether a leaf has had its go, started or not.
func (b *builder) tried(l layout.ID) bool {
	r := b.results[l]
	return r.Started() || r.Err != nil || r.Notice != ""
}

func (b *builder) failed(l layout.ID) bool { return !b.results[l].Started() && b.tried(l) }

// build starts the session with the first leaf that will start, then grows the
// rest of the tree from it. It returns the tree as built: the description
// without the leaves that did not start.
func (b *builder) build(ctx context.Context, root *layout.NodeDoc) (*layout.NodeDoc, error) {
	var first error
	for _, l := range root.Leaves() {
		if b.start(ctx, l, "", 0) {
			pruned := root.Prune(func(id layout.ID) bool { return !b.failed(id) })
			return b.grow(ctx, pruned, b.pane[l]), nil
		}
		if first == nil {
			first = b.results[l].Err
		}
	}
	if first == nil {
		first = errors.New("no pane was started")
	}
	return nil, first
}

// grow builds node n in the space pane have stands for. have is n's first
// leaf, already started.
func (b *builder) grow(ctx context.Context, n *layout.NodeDoc, have PaneID) *layout.NodeDoc {
	if n == nil || (n.A == nil && n.B == nil) {
		return n
	}
	// The second child first: splitting have now, while it is still the
	// node's whole space, is what gives the split this node's place in the
	// tree. The first leaf of the second child that starts stands for it.
	var got PaneID
	for _, l := range n.B.Leaves() {
		if b.start(ctx, l, have, n.Orient) {
			got = b.pane[l]
			break
		}
	}
	if got == "" {
		// Nothing on that side started: the first child has the space.
		return b.grow(ctx, n.A, have)
	}
	second := n.B.Prune(func(id layout.ID) bool { return !b.failed(id) })
	a := b.grow(ctx, n.A, have)
	second = b.grow(ctx, second, got)
	return &layout.NodeDoc{ID: n.ID, Orient: n.Orient, Ratio: n.Ratio, A: a, B: second}
}

// start starts leaf l: as the session's first pane when target is empty, else
// by splitting target. It reports whether the leaf has a pane.
func (b *builder) start(ctx context.Context, l layout.ID, target PaneID, o layout.Orient) bool {
	r := b.results[l]
	ls, err := b.plan(ctx, l)
	if err != nil {
		if errors.Is(err, ErrSkipped) {
			r.Notice = err.Error()
		} else {
			r.Err = err
		}
		return false
	}
	p, err := b.open(ctx, ls.Pane, target, o)
	if err != nil {
		r.Err = err
		return false
	}
	r.Command = ls.Pane.Command
	if len(ls.Fallback) > 0 && b.exitedWithin(ctx, p) {
		// Continuing failed at once. Put a fresh start in the same place:
		// the new pane is still a leaf next to target, so closing it gives
		// target the space back and splitting target again remakes the
		// same split.
		if err := b.discard(ctx, p, target); err != nil {
			r.Err = err
			return false
		}
		fb := ls.Pane
		fb.Command = ls.Fallback
		if p, err = b.open(ctx, fb, target, o); err != nil {
			r.Err = err
			return false
		}
		r.Command = ls.Fallback
	}
	r.Pane = p
	b.pane[l] = p
	return true
}

func (b *builder) open(ctx context.Context, spec PaneSpec, target PaneID, o layout.Orient) (PaneID, error) {
	if target == "" {
		info, err := b.m.Create(ctx, CreateSpec{Name: b.spec.Name, Origin: b.spec.Origin, Cols: b.spec.Cols, Rows: b.spec.Rows, First: &spec})
		if err != nil {
			return "", err
		}
		b.id = info.ID
		if len(info.Panes) > 0 {
			return info.Panes[0].ID, nil
		}
		if in, err := b.m.Get(ctx, info.ID); err == nil && len(in.Panes) > 0 {
			return in.Panes[0].ID, nil
		}
		return "", fmt.Errorf("session %s was created without a pane", info.ID)
	}
	spec.Target, spec.Split = target, o
	p, err := b.m.NewPane(ctx, b.id, spec)
	if err != nil {
		return "", err
	}
	return p.ID, nil
}

// discard removes a pane that exited at once: the whole session when it was
// the first pane, else just the pane.
func (b *builder) discard(ctx context.Context, p, target PaneID) error {
	if target != "" {
		return b.m.ClosePane(ctx, b.id, p)
	}
	if _, err := b.m.Get(ctx, b.id); err != nil {
		b.id = ""
		return nil // already reaped
	}
	if err := b.m.Kill(ctx, b.id); err != nil {
		return err
	}
	b.id = ""
	return nil
}

// exitedWithin watches pane p for the grace period and reports whether it
// exited. A session that has gone altogether counts as exited.
func (b *builder) exitedWithin(ctx context.Context, p PaneID) bool {
	deadline := time.Now().Add(b.grace)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(b.grace / 10):
		}
		in, err := b.m.Get(ctx, b.id)
		if err != nil {
			return errors.Is(err, ErrNoSession)
		}
		found := false
		for _, pi := range in.Panes {
			if pi.ID == p {
				found = true
				if pi.Exited {
					return true
				}
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// arrange moves every divider to its ratio, then sets focus and zoom. built is
// the tree as built, with leaves named as in the description.
func (b *builder) arrange(ctx context.Context, built *layout.NodeDoc) error {
	if built == nil || (built.A == nil && built.B == nil) && b.spec.Tree.Zoom == "" {
		return nil
	}
	var errs []error
	if built.A != nil {
		if err := b.ratios(ctx, built); err != nil {
			errs = append(errs, err)
		}
	}
	if p, ok := b.pane[b.spec.Tree.Focus]; ok {
		if err := b.m.Focus(ctx, b.id, p); err != nil {
			errs = append(errs, fmt.Errorf("focus: %w", err))
		}
	}
	if p, ok := b.pane[b.spec.Tree.Zoom]; ok && b.spec.Tree.Zoom != "" {
		if err := b.m.Zoom(ctx, b.id, p, true); err != nil {
			errs = append(errs, fmt.Errorf("zoom: %w", err))
		}
	}
	return errors.Join(errs...)
}

// ratios sets each split's ratio. The splits in the live tree have ids the
// Manager chose, so they are found by walking the live tree and the built one
// side by side; both have the same shape by construction, and a node where
// they do not agree is reported rather than guessed at.
func (b *builder) ratios(ctx context.Context, built *layout.NodeDoc) error {
	rs, ok := b.m.(RatioSetter)
	if !ok {
		return errors.New("split ratios were not restored: this session manager cannot move a divider")
	}
	in, err := b.m.Get(ctx, b.id)
	if err != nil {
		return fmt.Errorf("split ratios were not restored: %w", err)
	}
	if len(in.Layout) == 0 {
		return errors.New("split ratios were not restored: the session's layout is not known")
	}
	var live layout.WorkspaceDoc
	if err := json.Unmarshal(in.Layout, &live); err != nil {
		return fmt.Errorf("split ratios were not restored: %w", err)
	}
	var errs []error
	var walk func(want, have *layout.NodeDoc) bool
	walk = func(want, have *layout.NodeDoc) bool {
		if want == nil || want.A == nil {
			return true
		}
		if have == nil || have.A == nil || have.Orient != want.Orient {
			errs = append(errs, fmt.Errorf("split %s was not restored: the session's tree has a different shape there", want.ID))
			return true
		}
		if math.Abs(have.Ratio-want.Ratio) > 1e-9 && want.Ratio > 0 && want.Ratio < 1 {
			if err := rs.SetRatio(ctx, b.id, have.ID, want.Ratio); err != nil {
				// One refusal is the answer for every split: an older
				// daemon, or a connection that has gone.
				errs = append(errs, fmt.Errorf("split ratios were not restored: %w", err))
				return false
			}
		}
		return walk(want.A, have.A) && walk(want.B, have.B)
	}
	walk(built, live.Root)
	return errors.Join(errs...)
}
