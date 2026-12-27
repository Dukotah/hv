package fleet

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"tuios.dev/harness"
)

// Proc is one process as the harness registry wants to read it, plus the few
// facts a Session needs. It is a plain value so the whole source is testable
// without a process table.
type Proc struct {
	PID     int
	PPID    int
	Comm    string   // kernel process name, truncated
	Argv    []string // full command line
	Exe     string   // resolved executable, "" when unreadable
	CWD     string
	Started time.Time
}

func (p Proc) info() harness.ProcInfo {
	return harness.ProcInfo{Comm: p.Comm, Argv: p.Argv, Exe: p.Exe}
}

// ScreenFunc returns the last lines of a session's terminal screen, bottom line
// last, and whether a screen could be read at all.
//
// It exists because of a hard limit on Phase 1: harness classifies state by
// reading the bottom of a pane (Registry.Classify), and in Phase 1 hv owns no
// panes, so there is nothing to read. Identification works from the process
// table alone; state does not. Rather than invent a state, HarnessSource leaves
// State unknown and says so in StateReason, and Phase 2 — which does own panes —
// supplies a ScreenFunc and the same code starts answering working /
// needs_input / limit_reached with the library's own explanation attached.
type ScreenFunc func(ctx context.Context, s Session) ([]string, bool)

// HarnessSource identifies agent processes with tuios.dev/harness and, when a
// screen is available, classifies their state past the daemon's busy/idle.
//
// It is read-only. A per-process failure is skipped, never fatal: the fleet view
// survives one unreadable /proc entry.
type HarnessSource struct {
	// Registry holds the harness manifests (Claude Code, Codex and 24 more).
	Registry *harness.Registry
	// Procs lists candidate processes; nil uses gopsutil.
	Procs func(ctx context.Context) ([]Proc, error)
	// Screen reads a session's terminal tail; nil in Phase 1. See ScreenFunc.
	Screen ScreenFunc
	// Roots returns the pids of the processes hv's own panes started, or nil.
	// An agent found below one of them is reported under that pid, which is
	// the pid the pane knows. See anchor.go.
	Roots func(ctx context.Context) map[int]bool
	// Parents maps a pid to its parent for the whole machine; nil reads the
	// process tree when Roots needs a process the Procs list left out.
	Parents func(ctx context.Context) (map[int]int, error)
}

// NewHarnessSource loads the bundled manifests plus any in dirs. A manifest that
// fails to load is reported and the others still load, so the returned source is
// usable even with a non-nil error.
func NewHarnessSource(dirs ...string) (*HarnessSource, error) {
	reg, loadErrs := harness.Load(dirs...)
	var err error
	if len(loadErrs) > 0 {
		errs := make([]error, 0, len(loadErrs))
		for _, e := range loadErrs {
			errs = append(errs, e)
		}
		err = fmt.Errorf("harness manifests: %w", errors.Join(errs...))
	}
	return &HarnessSource{Registry: reg}, err
}

// Name identifies this source in diagnostics.
func (s *HarnessSource) Name() string { return "harness" }

// Scan identifies every agent process on this machine.
func (s *HarnessSource) Scan(ctx context.Context) ([]Session, error) {
	if s.Registry == nil {
		return nil, errors.New("harness source: no registry loaded")
	}
	list := s.Procs
	if list == nil {
		list = listProcs
	}
	procs, err := list(ctx)

	found := make([]identified, 0, 8)
	for _, p := range procs {
		if ctx.Err() != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		if isNPMInstallTitle(p.Argv) {
			continue
		}
		// IdentifyDetail rather than Identify: it also returns the manifest
		// predicate that fired ("comm=claude", "exe_glob=**/claude"), and a
		// wrong identification has to be traceable to one rule for the same
		// reason a wrong state does. The library's own words, as the contract
		// requires, not our paraphrase.
		id, rule, ok := s.identify(p)
		if !ok {
			continue
		}
		found = append(found, identified{proc: p, id: id, rule: rule})
	}
	// One agent is often several processes (a node launcher and the native
	// binary it starts), and the one hv's pane started may not be the one the
	// manifest recognises. See anchor.go.
	found = s.anchor(ctx, found, procs)

	sessions := make([]Session, 0, len(found))
	for _, f := range found {
		if ctx.Err() != nil {
			return sessions, errors.Join(err, ctx.Err())
		}
		sessions = append(sessions, s.sessionFor(ctx, f.id, f.rule, f.proc))
	}
	return sessions, err
}

// identify names the agent p is, and the manifest rule that said so.
//
// The bundled manifests spell install locations the Unix way: goose's wants
// **/.local/bin/goose, so the goose.exe its Windows installer puts in the same
// directory never matched. A process no manifest claims is asked about once
// more without the .exe. The second look still has to satisfy the whole
// manifest, location included, and it never overrides a first answer.
func (s *HarnessSource) identify(p Proc) (id, rule string, ok bool) {
	info := p.info()
	if id, rule, ok = s.Registry.IdentifyDetail(info); ok {
		return id, rule, true
	}
	const ext = ".exe"
	n := len(info.Exe) - len(ext)
	if n <= 0 || !strings.EqualFold(info.Exe[n:], ext) {
		return "", "", false
	}
	info.Exe = info.Exe[:n]
	return s.Registry.IdentifyDetail(info)
}

// npm can replace argv[0] with a title such as "npm install @openai/codex".
// Its final path segment then looks like a launcher to the harness registry.
// Filter install titles without excluding npm exec or the agent it launches.
func isNPMInstallTitle(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	command, args, _ := strings.Cut(argv[0], " ")
	if command != "npm" {
		return false
	}
	verb, _, _ := strings.Cut(args, " ")
	switch verb {
	case "install", "i", "add", "ci":
		return true
	default:
		return false
	}
}

// SessionAs builds the session for p as harness id without asking the manifests
// to identify it, for a caller that already knows which agent p is: hv started
// it from its own agent table. how says how it was identified, for StateReason.
//
// It exists because a pane's command line alone does not satisfy every
// manifest. Amp, goose and Qwen Code only trust their short names backed by an
// install location or a JS runtime ([detect.require]), which a bare `qwen` or
// `amp` cannot show, so `hv status` called a pane hv had itself started as
// `amp` unidentified.
func (s *HarnessSource) SessionAs(ctx context.Context, id, how string, p Proc) Session {
	return s.sessionFor(ctx, id, how, p)
}

func (s *HarnessSource) sessionFor(ctx context.Context, id, detectRule string, p Proc) Session {
	// Kind and Attachable are deliberately left zero. This source reads the
	// process table, which does not say whether a session is daemon-hosted, and
	// Merge must keep the daemon listing's answer rather than have it guessed
	// over. Same for Name and SessionID.
	sess := Session{
		ID:        "pid:" + strconv.Itoa(p.PID),
		PID:       p.PID,
		CWD:       p.CWD,
		Harness:   id,
		StartedAt: p.Started,
		ProcStart: p.Started,
		State:     StateUnknown,
	}
	sess.State, sess.StateReason = s.classify(ctx, id, sess)
	if sess.State != StateUnknown {
		sess.ScreenAt = time.Now()
	}
	if detectRule != "" {
		sess.StateReason += fmt.Sprintf(" (identified by %s)", detectRule)
	}
	return sess
}

// noScreenReason is why a process-table harness scan has no opinion on state.
const noScreenReason = "harness identified the agent from the process table but hv owns no pane for it, so there is no screen to classify (hv only observes agents other terminals own; start it with hv to get its state)"

func (s *HarnessSource) classify(ctx context.Context, id string, sess Session) (State, string) {
	if s.Screen == nil {
		return StateUnknown, fmt.Sprintf("%s [%s]", noScreenReason, id)
	}
	tail, ok := s.Screen(ctx, sess)
	if !ok || len(tail) == 0 {
		return StateUnknown, fmt.Sprintf("%s [%s]", noScreenReason, id)
	}
	// Claude Code's @-mention menu is not a turn (mention_menu.go).
	tail = MaskMentionMenu(id, tail)

	state, rule, ok := s.Registry.Classify(id, tail)
	if !ok {
		// The bundled rules have no opinion; hv's own, measured against the
		// real CLI, may (supplement.go).
		if sup, ids := Supplement(); sup != nil && ids[id] {
			if state, rule, ok := sup.Classify(id, tail); ok {
				return mapHarnessState(state), "hv supplement: " + matchedReason(sup, id, rule, state, tail)
			}
		}
		// Mandatory: carry the library's own explanation through. A screen that
		// matched nothing is a fact the Inbox has to be able to state.
		return StateUnknown, refusalReason(s.Registry, id, tail)
	}
	return mapHarnessState(state), matchedReason(s.Registry, id, rule, state, tail)
}

// mapHarnessState converts a harness state string to a fleet State. The four
// live values are identical by design, so this is a guard against a manifest
// naming something hv has never heard of, not a translation.
func mapHarnessState(state string) State {
	switch State(state) {
	case StateWorking, StateIdle, StateNeedsInput, StateLimitReached, StateDone:
		return State(state)
	}
	return StateUnknown
}

func matchedReason(reg *harness.Registry, id string, rule int, state string, tail []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "harness %s rule %d reports %s", id, rule, state)
	if kind := reg.RuleKind(id, rule); kind != "" {
		fmt.Fprintf(&b, " (%s)", kind)
	}
	if msg := reg.RuleMessage(id, rule); msg != "" {
		b.WriteString(": " + msg)
	}
	if prompt := reg.RulePrompt(id, rule, tail); prompt != "" {
		b.WriteString(" — on screen: " + prompt)
	}
	if waits := reg.WaitsOn(id, tail); waits != "" {
		b.WriteString(" — waits on " + waits)
	}
	return b.String()
}

// refusalReason renders why no screen rule matched, in the library's own terms:
// Explain reports, per rule, the strings that were missing or blocking.
func refusalReason(reg *harness.Registry, id string, tail []string) string {
	_, _, reports := reg.Explain(id, tail)
	var b strings.Builder
	fmt.Fprintf(&b, "harness %s read the screen and no rule matched", id)
	for _, r := range reports {
		if r.Matched {
			continue
		}
		if why := refusalDetail(r); why != "" {
			fmt.Fprintf(&b, "; rule %d (%s) refused: %s", r.Index, r.State, why)
			break
		}
	}
	return b.String()
}

func refusalDetail(r harness.RuleReport) string {
	switch {
	case len(r.Missing) > 0:
		return "missing " + strings.Join(r.Missing, ", ")
	case len(r.MissingRegex) > 0:
		return "no match for " + strings.Join(r.MissingRegex, ", ")
	case len(r.NoneOf) > 0:
		return "none of " + strings.Join(r.NoneOf, ", ")
	case len(r.Blocked) > 0:
		return "blocked by " + strings.Join(r.Blocked, ", ")
	case len(r.BlockedRegex) > 0:
		return "blocked by pattern " + strings.Join(r.BlockedRegex, ", ")
	case len(r.Groups) > 0:
		return strings.Join(r.Groups, ", ")
	case r.NoRegion:
		return "its region is not on the screen"
	case r.NoDialog:
		return "its strings are on the screen but not inside one dialog box"
	case r.Empty:
		return "the rule names no strings at all"
	}
	return ""
}

var _ Source = (*HarnessSource)(nil)
