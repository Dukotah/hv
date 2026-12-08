package fleet

import (
	"context"
	"sort"
)

// One agent, several processes.
//
// Claude Code's native build is one process, and hv was first written against
// it: the pane's child IS the agent, and the pid joins the process scan to the
// pane. Most other agents are not like that:
//
//   - npm-installed Codex is `node .../@openai/codex/bin/codex.js`, which starts
//     the native `codex` binary. Both are identified as Codex, so one agent was
//     two rows, one of them "state unknown" forever.
//   - On Windows a pane runs `codex.cmd` or `gemini.cmd`, so the pane's child is
//     cmd.exe, and the agent the manifests recognise is a grandchild. The pid
//     join failed, the Console did not know the agent was its own, and its
//     screen was never read: no working / idle / needs-input at all.
//
// anchor fixes both. Of several processes identified as the same harness in one
// ancestry line only the outermost is kept, and an agent whose ancestry reaches
// a process an hv pane started is reported under that pane's pid.

// identified is one process a manifest recognised.
type identified struct {
	proc     Proc
	id, rule string
}

// maxAnchorDepth bounds an ancestry walk: pane → shell or cmd.exe → launcher →
// agent is three; a little room beyond that is for wrappers (npx, uv, a
// version manager shim).
const maxAnchorDepth = 6

func (s *HarnessSource) anchor(ctx context.Context, found []identified, procs []Proc) []identified {
	if len(found) == 0 {
		return found
	}
	parent := make(map[int]int, len(procs))
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	var roots map[int]bool
	if s.Roots != nil {
		roots = s.Roots(ctx)
	}
	// The Procs list may be a pre-filtered one (Windows lists only candidate
	// image names), so a walk toward a root can need processes it left out.
	// The full tree is read once, and only when a root is in play.
	loaded := false
	parentOf := func(pid int) (int, bool) {
		if pp, ok := parent[pid]; ok {
			return pp, true
		}
		if loaded || len(roots) == 0 {
			return 0, false
		}
		loaded = true
		full, err := s.parents(ctx)
		if err != nil {
			return 0, false
		}
		for k, v := range full {
			if _, ok := parent[k]; !ok {
				parent[k] = v
			}
		}
		pp, ok := parent[pid]
		return pp, ok
	}

	byPID := make(map[int]int, len(found))
	for i, f := range found {
		byPID[f.proc.PID] = i
	}

	type placed struct {
		identified
		key, depth int
	}
	var out []placed
	for _, f := range found {
		key, depth, drop := f.proc.PID, 0, false
		cur := f.proc.PID
		for d := 1; d <= maxAnchorDepth; d++ {
			if roots[cur] {
				break
			}
			pp, ok := parentOf(cur)
			if !ok || pp <= 1 || pp == cur {
				break
			}
			if j, ok := byPID[pp]; ok && found[j].id == f.id {
				// An outer process of the same agent is listed: it speaks
				// for this one.
				drop = true
				break
			}
			cur = pp
			if roots[cur] {
				key, depth = cur, d
				break
			}
		}
		if roots[f.proc.PID] {
			key, depth = f.proc.PID, 0
		}
		if drop {
			continue
		}
		f.proc.PID = key
		out = append(out, placed{identified: f, key: key, depth: depth})
	}

	// Two agents of the same pane are one row; the one nearest the pane wins.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].key != out[j].key {
			return out[i].key < out[j].key
		}
		return out[i].depth < out[j].depth
	})
	res := make([]identified, 0, len(out))
	for i, p := range out {
		if i > 0 && out[i-1].key == p.key {
			continue
		}
		res = append(res, p.identified)
	}
	return res
}

func (s *HarnessSource) parents(ctx context.Context) (map[int]int, error) {
	if s.Parents != nil {
		return s.Parents(ctx)
	}
	kids, err := childMapFn(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int]int, len(kids)*2)
	for pp, list := range kids {
		for _, pid := range list {
			out[pid] = pp
		}
	}
	return out, nil
}
